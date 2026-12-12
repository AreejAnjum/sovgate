package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBreakerOpensAndRecovers(t *testing.T) {
	b := NewBreaker(3, time.Minute)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if !b.Allow() {
			t.Fatalf("closed breaker refused request %d", i)
		}
		b.Failure()
	}
	if b.State() != Open || b.Allow() {
		t.Fatal("breaker should be open after 3 failures")
	}

	now = now.Add(time.Minute)
	if !b.Allow() {
		t.Fatal("cooldown passed, trial request should be allowed")
	}
	if b.State() != HalfOpen {
		t.Fatalf("state = %s", b.State())
	}
	if b.Allow() {
		t.Fatal("only one trial at a time")
	}
	b.Failure()
	if b.State() != Open {
		t.Fatal("failed trial should reopen")
	}

	now = now.Add(time.Minute)
	if !b.Allow() {
		t.Fatal("second trial refused")
	}
	b.Success()
	if b.State() != Closed || !b.Allow() {
		t.Fatal("successful trial should close")
	}
}

func TestBreakerSuccessResetsCount(t *testing.T) {
	b := NewBreaker(2, time.Minute)
	b.Failure()
	b.Success()
	b.Failure()
	if b.State() != Closed {
		t.Fatal("failures should be consecutive")
	}
}

type fake struct {
	srv   *httptest.Server
	hits  atomic.Int32
	model atomic.Value
}

func newFake(t *testing.T, status int) *fake {
	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.model.Store(body.Model)
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func backend(name, url string) *Backend {
	return NewBackend(name, url+"/v1", "secret", time.Second, NewBreaker(2, time.Minute))
}

func payload(m string) ([]byte, error) { return json.Marshal(map[string]string{"model": m}) }

func TestFailoverOn5xx(t *testing.T) {
	bad, good := newFake(t, 503), newFake(t, 200)
	r := NewRouter()
	r.Add("llama", Route{backend("primary", bad.srv.URL), "llama-primary"}, Route{backend("fallback", good.srv.URL), "llama-fallback"})

	res, err := r.Do(context.Background(), "llama", "/chat/completions", payload)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Response.Body.Close()
	if res.Backend != "fallback" || res.Attempts != 2 || res.Response.StatusCode != 200 {
		t.Fatalf("result = %+v", res)
	}
	if good.model.Load() != "llama-fallback" {
		t.Fatalf("fallback got model %v", good.model.Load())
	}
}

func TestBreakerSkipsDeadBackend(t *testing.T) {
	bad, good := newFake(t, 500), newFake(t, 200)
	r := NewRouter()
	r.Add("m", Route{backend("primary", bad.srv.URL), "m"}, Route{backend("fallback", good.srv.URL), "m"})
	for i := 0; i < 5; i++ {
		res, err := r.Do(context.Background(), "m", "/chat/completions", payload)
		if err != nil {
			t.Fatal(err)
		}
		res.Response.Body.Close()
	}
	if got := bad.hits.Load(); got != 2 {
		t.Fatalf("dead backend got %d requests, breaker should stop it after 2", got)
	}
}

func TestConnectionErrorFailsOver(t *testing.T) {
	good := newFake(t, 200)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	r := NewRouter()
	r.Add("m", Route{backend("dead", deadURL), "m"}, Route{backend("good", good.srv.URL), "m"})
	res, err := r.Do(context.Background(), "m", "/chat/completions", payload)
	if err != nil {
		t.Fatal(err)
	}
	res.Response.Body.Close()
	if res.Backend != "good" {
		t.Fatalf("backend = %s", res.Backend)
	}
}

func TestAllFailReturnsLastResponse(t *testing.T) {
	a, b := newFake(t, 502), newFake(t, 503)
	r := NewRouter()
	r.Add("m", Route{backend("a", a.srv.URL), "m"}, Route{backend("b", b.srv.URL), "m"})
	res, err := r.Do(context.Background(), "m", "/chat/completions", payload)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Response.Body.Close()
	if res.Response.StatusCode != 503 || res.Backend != "" {
		t.Fatalf("want last upstream error passed through, got %+v", res)
	}
}

func TestNoHealthyBackend(t *testing.T) {
	r := NewRouter()
	bk := backend("a", "http://127.0.0.1:1")
	bk.Breaker.Failure()
	bk.Breaker.Failure()
	r.Add("m", Route{bk, "m"})
	if _, err := r.Do(context.Background(), "m", "/chat/completions", payload); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if _, err := r.Do(context.Background(), "other", "/chat/completions", payload); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("want ErrUnknownModel, got %v", err)
	}
}

func TestRateLimitedFailsOverWithoutTrippingBreaker(t *testing.T) {
	busy, good := newFake(t, 429), newFake(t, 200)
	r := NewRouter()
	bb := backend("busy", busy.srv.URL)
	r.Add("m", Route{bb, "m"}, Route{backend("good", good.srv.URL), "m"})
	for i := 0; i < 5; i++ {
		res, err := r.Do(context.Background(), "m", "/chat/completions", payload)
		if err != nil {
			t.Fatal(err)
		}
		res.Response.Body.Close()
	}
	if bb.Breaker.State() != Closed {
		t.Fatal("429 must not open the breaker")
	}
}

func TestClientCancelDoesNotTripBreaker(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices a closed connection once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	bk := NewBackend("slow", slow.URL, "", 5*time.Second, NewBreaker(1, time.Minute))
	r := NewRouter()
	r.Add("m", Route{bk, "m"})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Do(ctx, "m", "/chat/completions", payload); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if bk.Breaker.State() != Closed {
		t.Fatal("client timeout opened the breaker")
	}
}

func TestModelsAndBackends(t *testing.T) {
	shared := backend("shared", "http://x")
	r := NewRouter()
	r.Add("b", Route{shared, "b"})
	r.Add("a", Route{shared, "a"}, Route{backend("other", "http://y"), "a"})
	if got := r.Models(); len(got) != 2 || got[0] != "b" {
		t.Fatalf("models = %v", got)
	}
	if got := r.Backends(); len(got) != 2 {
		t.Fatalf("backends = %d", len(got))
	}
}
