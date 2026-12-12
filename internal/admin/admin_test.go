package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AreejAnjum/sovgate/internal/auth"
	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

type client struct {
	t   *testing.T
	srv *httptest.Server
	a   *auth.Authenticator
}

func newClient(t *testing.T) *client {
	s := store.NewMemory()
	a := auth.NewAuthenticator(s, time.Minute)
	r := upstream.NewRouter()
	r.Add("llama-70b", upstream.Route{Backend: upstream.NewBackend("stackit", "http://x/v1", "", time.Second, upstream.NewBreaker(3, time.Minute)), UpstreamModel: "x"})
	api := New(s, a, r, "admin-secret", slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &client{t: t, srv: srv, a: a}
}

func (c *client) do(method, path, body string, out any) int {
	c.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, rd)
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestRequiresAdminToken(t *testing.T) {
	c := newClient(t)
	resp, err := http.Get(c.srv.URL + "/admin/v1/teams")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestTeamAndKeyLifecycle(t *testing.T) {
	c := newClient(t)

	var team store.Team
	if code := c.do("POST", "/admin/v1/teams", `{"name":"search","monthly_token_limit":100000,"requests_per_minute":60}`, &team); code != 201 {
		t.Fatalf("create team: %d", code)
	}
	if team.ID == "" || team.RedactionMode != "redact" {
		t.Fatalf("team %+v (redaction should default to redact)", team)
	}
	if code := c.do("POST", "/admin/v1/teams", `{"name":"search"}`, nil); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}

	var key struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if code := c.do("POST", "/admin/v1/teams/"+team.ID+"/keys", `{"name":"ci"}`, &key); code != 201 {
		t.Fatalf("create key: %d", code)
	}
	if !strings.HasPrefix(key.Key, "sg_"+key.ID+"_") {
		t.Fatalf("key = %+v", key)
	}
	if _, err := c.a.Authenticate(t.Context(), key.Key); err != nil {
		t.Fatalf("new key does not authenticate: %v", err)
	}

	var keys struct{ Data []map[string]any }
	c.do("GET", "/admin/v1/teams/"+team.ID+"/keys", "", &keys)
	if len(keys.Data) != 1 || keys.Data[0]["key"] != nil {
		t.Fatalf("key list must not contain secrets: %+v", keys.Data)
	}

	if code := c.do("DELETE", "/admin/v1/keys/"+key.ID, "", nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	// The authenticator cached the key above; revoke through the API must
	// evict it on this replica right away.
	if _, err := c.a.Authenticate(t.Context(), key.Key); err == nil {
		t.Fatal("revoked key still authenticates")
	}
}

func TestUpdateTeamValidation(t *testing.T) {
	c := newClient(t)
	var team store.Team
	c.do("POST", "/admin/v1/teams", `{"name":"analytics"}`, &team)

	cases := map[string]int{
		`{"redaction_mode":"block","allowed_models":["llama-70b"]}`: 200,
		`{"redaction_mode":"shout"}`:                                400,
		`{"allowed_models":["gpt-9"]}`:                              400,
		`{"monthly_token_limit":-1}`:                                400,
		`{"name":"other"}`:                                          400,
		`{"unknown_field":1}`:                                       400,
	}
	for body, want := range cases {
		if code := c.do("PATCH", "/admin/v1/teams/"+team.ID, body, nil); code != want {
			t.Errorf("%s: got %d want %d", body, code, want)
		}
	}
	var got store.Team
	c.do("GET", "/admin/v1/teams/"+team.ID, "", &got)
	if got.RedactionMode != "block" || len(got.AllowedModels) != 1 {
		t.Fatalf("update not applied: %+v", got)
	}
	if code := c.do("PATCH", "/admin/v1/teams/missing", `{}`, nil); code != 404 {
		t.Fatalf("missing team: %d", code)
	}
}

func TestBadTeamNames(t *testing.T) {
	c := newClient(t)
	for _, body := range []string{`{}`, `{"name":"A"}`, `{"name":"Has Spaces"}`, `{"name":"-dash"}`} {
		if code := c.do("POST", "/admin/v1/teams", body, nil); code != 400 {
			t.Errorf("%s: %d", body, code)
		}
	}
}

func TestUsageAndBackends(t *testing.T) {
	c := newClient(t)
	var team store.Team
	c.do("POST", "/admin/v1/teams", `{"name":"usage"}`, &team)

	var sum store.Summary
	if code := c.do("GET", "/admin/v1/teams/"+team.ID+"/usage?period=2026-12", "", &sum); code != 200 || sum.Period != "2026-12" {
		t.Fatalf("usage: %d %+v", code, sum)
	}
	if code := c.do("GET", "/admin/v1/teams/"+team.ID+"/usage?period=december", "", nil); code != 400 {
		t.Fatalf("bad period: %d", code)
	}

	var bs struct {
		Data []struct{ Name, Breaker string }
	}
	c.do("GET", "/admin/v1/backends", "", &bs)
	if len(bs.Data) != 1 || bs.Data[0].Breaker != "closed" {
		t.Fatalf("backends %+v", bs.Data)
	}
}
