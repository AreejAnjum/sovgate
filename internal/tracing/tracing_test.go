package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDisabledWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	on, shutdown, err := Setup(context.Background(), "sovgate", "test")
	if err != nil || on {
		t.Fatalf("on=%v err=%v", on, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSpansReachCollectorAndTraceHeaderIsForwarded(t *testing.T) {
	var exported atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			exported.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)

	on, shutdown, err := Setup(context.Background(), "sovgate", "test")
	if err != nil || !on {
		t.Fatalf("on=%v err=%v", on, err)
	}

	// The backend should see a traceparent header from the gateway.
	var gotTraceparent atomic.Value
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent.Store(r.Header.Get("traceparent"))
	}))
	defer backend.Close()
	client := &http.Client{Transport: Transport(http.DefaultTransport)}

	gw := httptest.NewServer(Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, backend.URL, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}), "test"))
	defer gw.Close()

	resp, err := http.Get(gw.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exported.Load() == 0 {
		t.Fatal("no spans were exported to the collector")
	}
	if tp, _ := gotTraceparent.Load().(string); len(tp) != 55 {
		t.Fatalf("backend got traceparent %q", tp)
	}
}
