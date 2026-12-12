package metrics

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AreejAnjum/sovgate/internal/gateway"
	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

var _ gateway.Observer = (*Prometheus)(nil)

func scrape(t *testing.T, p *Prometheus) string {
	t.Helper()
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestExposition(t *testing.T) {
	p := New()
	p.InitBackend("stackit")
	p.Request("search", "llama", "stackit", 200, true, 1500*time.Millisecond)
	p.Tokens("search", "llama", 12, 30, false)
	p.Tokens("search", "llama", 0, 0, true)
	p.Redacted("search", redact.Email, 2)
	p.Rejected("search", "quota_exceeded")
	p.TimeToFirstByte("llama", "stackit", 300*time.Millisecond)
	p.UpstreamAttempt("stackit", 503, nil, time.Second)
	p.UpstreamAttempt("stackit", 0, errors.New("refused"), time.Second)
	p.UpstreamAttempt("stackit", 200, nil, time.Second)
	p.BreakerState("vllm", upstream.Open)

	out := scrape(t, p)
	for _, want := range []string{
		`sovgate_requests_total{backend="stackit",code="200",model="llama",stream="true",team="search"} 1`,
		`sovgate_tokens_total{estimated="false",kind="completion",model="llama",team="search"} 30`,
		`sovgate_redactions_total{kind="EMAIL",team="search"} 2`,
		`sovgate_rejections_total{reason="quota_exceeded",team="search"} 1`,
		`sovgate_upstream_attempts_total{backend="stackit",outcome="5xx"} 1`,
		`sovgate_upstream_attempts_total{backend="stackit",outcome="error"} 1`,
		`sovgate_breaker_state{backend="stackit"} 0`,
		`sovgate_breaker_state{backend="vllm"} 1`,
		`sovgate_time_to_first_byte_seconds_count{backend="stackit",model="llama"} 1`,
		`go_goroutines`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(out, `estimated="true"`) {
		t.Error("zero token counts should not create series")
	}
}
