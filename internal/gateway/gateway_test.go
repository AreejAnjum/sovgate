package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AreejAnjum/sovgate/internal/auth"
	"github.com/AreejAnjum/sovgate/internal/ratelimit"
	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// fakeLLM is a tiny OpenAI-compatible upstream that records what it received.
type fakeLLM struct {
	srv       *httptest.Server
	status    int
	withUsage bool

	mu   sync.Mutex
	last map[string]any
	hits int
}

func newFakeLLM(t *testing.T) *fakeLLM {
	f := &fakeLLM{status: 200, withUsage: true}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLLM) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.last, f.hits = body, f.hits+1
	status, withUsage := f.status, f.withUsage
	f.mu.Unlock()

	if status != 200 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"upstream says no"}}`)
		return
	}
	if body["stream"] == true {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, word := range []string{"Hel", "lo ", "there"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", word)
			fl.Flush()
		}
		if withUsage {
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"c1","choices":[{"message":{"role":"assistant","content":"Hello there"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
}

func (f *fakeLLM) setStatus(status int) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func (f *fakeLLM) setUsage(on bool) {
	f.mu.Lock()
	f.withUsage = on
	f.mu.Unlock()
}

func (f *fakeLLM) lastBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func (f *fakeLLM) hitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

type env struct {
	gw      *Gateway
	srv     *httptest.Server
	store   *store.Memory
	team    store.Team
	key     string
	primary *fakeLLM
	backup  *fakeLLM
	obs     *recorder
}

type recorder struct {
	Nop
	mu       sync.Mutex
	rejected []string
	redacted map[redact.Kind]int
}

func (r *recorder) Rejected(_, reason string) {
	r.mu.Lock()
	r.rejected = append(r.rejected, reason)
	r.mu.Unlock()
}

func (r *recorder) Redacted(_ string, k redact.Kind, n int) {
	r.mu.Lock()
	if r.redacted == nil {
		r.redacted = map[redact.Kind]int{}
	}
	r.redacted[k] += n
	r.mu.Unlock()
}

func setup(t *testing.T, team store.Team) *env {
	t.Helper()
	ctx := context.Background()
	s := store.NewMemory()
	if team.ID == "" {
		team.ID = "team1"
	}
	if team.Name == "" {
		team.Name = "search"
	}
	team, err := s.CreateTeam(ctx, team)
	if err != nil {
		t.Fatal(err)
	}
	plain, id, hash, _ := auth.NewKey()
	if _, err := s.CreateKey(ctx, store.Key{ID: id, TeamID: team.ID, Hash: hash}); err != nil {
		t.Fatal(err)
	}

	primary, backup := newFakeLLM(t), newFakeLLM(t)
	router := upstream.NewRouter()
	router.Add("llama-70b",
		upstream.Route{Backend: upstream.NewBackend("stackit", primary.srv.URL, "k", time.Second, upstream.NewBreaker(3, time.Minute)), UpstreamModel: "meta-llama/Llama-3.3-70B-Instruct"},
		upstream.Route{Backend: upstream.NewBackend("vllm-local", backup.srv.URL, "", time.Second, upstream.NewBreaker(3, time.Minute)), UpstreamModel: "llama-local"},
	)
	router.Add("small", upstream.Route{Backend: upstream.NewBackend("stackit-small", primary.srv.URL, "k", time.Second, upstream.NewBreaker(3, time.Minute)), UpstreamModel: "small"})

	obs := &recorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := New(auth.NewAuthenticator(s, 0), ratelimit.NewMemory(), s, router, obs, log, Options{DefaultMaxTokens: 100, MaxBodyBytes: 64 << 10})
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	return &env{gw: gw, srv: srv, store: s, team: team, key: plain, primary: primary, backup: backup, obs: obs}
}

func (e *env) post(t *testing.T, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (e *env) summary(t *testing.T) store.Summary {
	t.Helper()
	s, err := e.store.UsageSummary(context.Background(), e.team.ID, store.Period(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Error struct{ Code string }
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return body.Error.Code
}

const hello = `{"model":"llama-70b","messages":[{"role":"user","content":"Say hello"}]}`

func TestNonStreamingCompletionBooksRealUsage(t *testing.T) {
	e := setup(t, store.Team{})
	resp := e.post(t, hello)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Sovgate-Backend") != "stackit" || resp.Header.Get("X-Request-ID") == "" {
		t.Fatalf("headers %v", resp.Header)
	}
	if got := e.primary.lastBody()["model"]; got != "meta-llama/Llama-3.3-70B-Instruct" {
		t.Fatalf("upstream got model %v, want the backend specific name", got)
	}
	sum := e.summary(t)
	if sum.Used != 12 || sum.Reserved != 0 {
		t.Fatalf("summary %+v, want 12 used and nothing left reserved", sum)
	}
	if sum.ByModel["llama-70b"].Requests != 1 {
		t.Fatalf("usage event missing: %+v", sum.ByModel)
	}
}

func TestStreamingPassesThroughAndUsesFinalUsageChunk(t *testing.T) {
	e := setup(t, store.Team{})
	resp := e.post(t, `{"model":"llama-70b","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var text strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sawDone := false
	for sc.Scan() {
		line := sc.Text()
		if line == "data: [DONE]" {
			sawDone = true
		}
		if strings.Contains(line, `"content"`) {
			var c struct {
				Choices []struct{ Delta struct{ Content string } }
			}
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &c)
			text.WriteString(c.Choices[0].Delta.Content)
		}
	}
	if text.String() != "Hello there" || !sawDone {
		t.Fatalf("stream content %q done=%v", text.String(), sawDone)
	}
	opts, _ := e.primary.lastBody()["stream_options"].(map[string]any)
	if opts["include_usage"] != true {
		t.Fatal("gateway did not ask for a usage chunk")
	}
	if sum := e.summary(t); sum.Used != 15 {
		t.Fatalf("used %d, want 15 from the usage chunk", sum.Used)
	}
}

func TestStreamingWithoutUsageFallsBackToEstimate(t *testing.T) {
	e := setup(t, store.Team{})
	e.primary.setUsage(false)
	resp := e.post(t, `{"model":"llama-70b","stream":true,"messages":[{"role":"user","content":"12345678"}]}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// prompt: 8 chars -> 3 tokens, completion: "Hello there" 11 chars -> 3 tokens
	if sum := e.summary(t); sum.Used != 6 {
		t.Fatalf("used %d, want the estimate of 6", sum.Used)
	}
}

func TestRedactionRewritesPromptBeforeForwarding(t *testing.T) {
	e := setup(t, store.Team{RedactionMode: redact.ModeRedact})
	resp := e.post(t, `{"model":"llama-70b","messages":[{"role":"user","content":"Mail anna@example.de, IBAN DE89 3704 0044 0532 0130 00"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	sent, _ := json.Marshal(e.primary.lastBody())
	if strings.Contains(string(sent), "anna@example.de") || strings.Contains(string(sent), "3704") {
		t.Fatalf("personal data reached the upstream: %s", sent)
	}
	if !strings.Contains(string(sent), "[EMAIL_1]") || !strings.Contains(string(sent), "[IBAN_1]") {
		t.Fatalf("placeholders missing: %s", sent)
	}
	if resp.Header.Get("X-Sovgate-Redactions") != "2" {
		t.Fatalf("redaction header = %q", resp.Header.Get("X-Sovgate-Redactions"))
	}
	if e.obs.redacted[redact.Email] != 1 || e.obs.redacted[redact.IBAN] != 1 {
		t.Fatalf("observer saw %v", e.obs.redacted)
	}
}

func TestBlockModeRejectsWithoutCallingUpstream(t *testing.T) {
	e := setup(t, store.Team{RedactionMode: redact.ModeBlock})
	resp := e.post(t, `{"model":"llama-70b","messages":[{"role":"user","content":"card 4111 1111 1111 1111"}]}`)
	if resp.StatusCode != 400 || errorCode(t, resp) != "pii_detected" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if e.primary.hitCount() != 0 {
		t.Fatal("upstream was called")
	}
}

func TestOffModeForwardsAsIs(t *testing.T) {
	e := setup(t, store.Team{RedactionMode: redact.ModeOff})
	e.post(t, `{"model":"llama-70b","messages":[{"role":"user","content":"anna@example.de"}]}`)
	sent, _ := json.Marshal(e.primary.lastBody())
	if !strings.Contains(string(sent), "anna@example.de") {
		t.Fatal("off mode changed the prompt")
	}
}

func TestQuotaExceeded(t *testing.T) {
	e := setup(t, store.Team{MonthlyTokenLimit: 50})
	// Reservation is prompt estimate + default max tokens (100), which is
	// more than the whole budget.
	resp := e.post(t, hello)
	if resp.StatusCode != 429 || errorCode(t, resp) != "quota_exceeded" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if e.primary.hitCount() != 0 {
		t.Fatal("upstream was called over quota")
	}
	// A smaller max_tokens fits.
	resp = e.post(t, `{"model":"llama-70b","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("small request status %d", resp.StatusCode)
	}
}

func TestRateLimit(t *testing.T) {
	e := setup(t, store.Team{RequestsPerMinute: 2})
	for i := 0; i < 2; i++ {
		if resp := e.post(t, hello); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	resp := e.post(t, hello)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" || errorCode(t, resp) != "rate_limit_exceeded" {
		t.Fatalf("status %d retry %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestModelChecks(t *testing.T) {
	e := setup(t, store.Team{AllowedModels: []string{"small"}})
	if resp := e.post(t, `{"model":"gpt-9","messages":[{"role":"user","content":"x"}]}`); resp.StatusCode != 404 {
		t.Fatalf("unknown model: %d", resp.StatusCode)
	}
	if resp := e.post(t, hello); resp.StatusCode != 403 || errorCode(t, resp) != "model_not_allowed" {
		t.Fatalf("forbidden model: %d", resp.StatusCode)
	}
	if resp := e.post(t, `{"model":"small","messages":[{"role":"user","content":"x"}]}`); resp.StatusCode != 200 {
		t.Fatalf("allowed model: %d", resp.StatusCode)
	}
}

func TestFailoverToSecondBackend(t *testing.T) {
	e := setup(t, store.Team{})
	e.primary.setStatus(503)
	resp := e.post(t, hello)
	if resp.StatusCode != 200 || resp.Header.Get("X-Sovgate-Backend") != "vllm-local" {
		t.Fatalf("status %d backend %q", resp.StatusCode, resp.Header.Get("X-Sovgate-Backend"))
	}
	if e.backup.lastBody()["model"] != "llama-local" {
		t.Fatal("backup got the wrong model name")
	}
}

func TestAllBackendsDownReleasesReservation(t *testing.T) {
	e := setup(t, store.Team{MonthlyTokenLimit: 1000})
	e.primary.setStatus(500)
	e.backup.setStatus(500)
	resp := e.post(t, hello)
	if resp.StatusCode != 500 {
		t.Fatalf("want the upstream 500 passed through, got %d", resp.StatusCode)
	}
	if sum := e.summary(t); sum.Used != 0 || sum.Reserved != 0 {
		t.Fatalf("failed request was billed: %+v", sum)
	}
}

func TestUnauthorizedAndBadInput(t *testing.T) {
	e := setup(t, store.Team{})
	resp, _ := http.Post(e.srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(hello))
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	if r := e.post(t, `{"model":"llama-70b"}`); r.StatusCode != 400 {
		t.Fatalf("bad body: %d", r.StatusCode)
	}
	big := `{"model":"llama-70b","messages":[{"role":"user","content":"` + strings.Repeat("a", 70<<10) + `"}]}`
	if r := e.post(t, big); r.StatusCode != 413 {
		t.Fatalf("large body: %d", r.StatusCode)
	}
}

func TestListModelsFiltersByTeam(t *testing.T) {
	e := setup(t, store.Team{AllowedModels: []string{"small"}})
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Data []struct{ ID string } }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Data) != 1 || out.Data[0].ID != "small" {
		t.Fatalf("models = %+v", out.Data)
	}
}

func TestIncomingRequestIDIsKept(t *testing.T) {
	e := setup(t, store.Team{})
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/chat/completions", strings.NewReader(hello))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("X-Request-ID", "trace-abc.123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Request-ID") != "trace-abc.123" {
		t.Fatalf("request id = %q", resp.Header.Get("X-Request-ID"))
	}
}
