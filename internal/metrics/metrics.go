// Package metrics exposes the gateway's numbers to Prometheus. The names here
// are what deploy/compose/alerts.yml and the Grafana dashboard query, so a
// rename needs both updated.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// LLM latencies are long and spread out: from a cached 50ms answer to a
// two minute stream. The default buckets stop at 10s.
var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 40, 80, 160}

// Prometheus implements gateway.Observer and the router and breaker hooks.
type Prometheus struct {
	registry *prometheus.Registry

	requests        *prometheus.CounterVec
	duration        *prometheus.HistogramVec
	ttfb            *prometheus.HistogramVec
	tokens          *prometheus.CounterVec
	redactions      *prometheus.CounterVec
	rejections      *prometheus.CounterVec
	upstreamTries   *prometheus.CounterVec
	upstreamLatency *prometheus.HistogramVec
	breaker         *prometheus.GaugeVec
}

// New registers every collector on a fresh registry.
func New() *Prometheus {
	reg := prometheus.NewRegistry()
	p := &Prometheus{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sovgate_requests_total",
			Help: "Finished chat requests that passed authentication and validation.",
		}, []string{"team", "model", "backend", "code", "stream"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sovgate_request_duration_seconds",
			Help:    "Time from request to the last byte sent to the client.",
			Buckets: latencyBuckets,
		}, []string{"model", "stream"}),
		ttfb: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sovgate_time_to_first_byte_seconds",
			Help:    "Time until the first streamed chunk reached the client, roughly time to first token.",
			Buckets: latencyBuckets,
		}, []string{"model", "backend"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sovgate_tokens_total",
			Help: "Tokens booked against team budgets.",
		}, []string{"team", "model", "kind", "estimated"}),
		redactions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sovgate_redactions_total",
			Help: "Distinct personal data values removed from prompts.",
		}, []string{"team", "kind"}),
		rejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sovgate_rejections_total",
			Help: "Requests the gateway refused itself.",
		}, []string{"team", "reason"}),
		upstreamTries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sovgate_upstream_attempts_total",
			Help: "Attempts to reach a backend, including failed ones that led to failover.",
		}, []string{"backend", "outcome"}),
		upstreamLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sovgate_upstream_duration_seconds",
			Help:    "Time until a backend answered with headers.",
			Buckets: latencyBuckets,
		}, []string{"backend"}),
		breaker: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "sovgate_breaker_state",
			Help: "Circuit breaker state per backend: 0 closed, 1 open, 2 half open.",
		}, []string{"backend"}),
	}
	reg.MustRegister(
		p.requests, p.duration, p.ttfb, p.tokens, p.redactions, p.rejections,
		p.upstreamTries, p.upstreamLatency, p.breaker,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return p
}

// Handler serves /metrics.
func (p *Prometheus) Handler() http.Handler {
	return promhttp.HandlerFor(p.registry, promhttp.HandlerOpts{Registry: p.registry})
}

// Request implements gateway.Observer.
func (p *Prometheus) Request(team, model, backend string, status int, stream bool, took time.Duration) {
	s := strconv.FormatBool(stream)
	p.requests.WithLabelValues(team, model, backend, strconv.Itoa(status), s).Inc()
	p.duration.WithLabelValues(model, s).Observe(took.Seconds())
}

// Tokens implements gateway.Observer.
func (p *Prometheus) Tokens(team, model string, prompt, completion int64, estimated bool) {
	e := strconv.FormatBool(estimated)
	if prompt > 0 {
		p.tokens.WithLabelValues(team, model, "prompt", e).Add(float64(prompt))
	}
	if completion > 0 {
		p.tokens.WithLabelValues(team, model, "completion", e).Add(float64(completion))
	}
}

// Redacted implements gateway.Observer.
func (p *Prometheus) Redacted(team string, kind redact.Kind, n int) {
	p.redactions.WithLabelValues(team, string(kind)).Add(float64(n))
}

// Rejected implements gateway.Observer.
func (p *Prometheus) Rejected(team, reason string) {
	p.rejections.WithLabelValues(team, reason).Inc()
}

// TimeToFirstByte implements gateway.Observer.
func (p *Prometheus) TimeToFirstByte(model, backend string, took time.Duration) {
	p.ttfb.WithLabelValues(model, backend).Observe(took.Seconds())
}

// UpstreamAttempt is the router's OnAttempt hook.
func (p *Prometheus) UpstreamAttempt(backend string, status int, err error, took time.Duration) {
	outcome := "ok"
	switch {
	case err != nil:
		outcome = "error"
	case status == http.StatusTooManyRequests:
		outcome = "429"
	case status >= 500:
		outcome = "5xx"
	case status >= 400:
		outcome = "4xx"
	}
	p.upstreamTries.WithLabelValues(backend, outcome).Inc()
	if err == nil {
		p.upstreamLatency.WithLabelValues(backend).Observe(took.Seconds())
	}
}

// BreakerState records a breaker transition.
func (p *Prometheus) BreakerState(backend string, s upstream.State) {
	p.breaker.WithLabelValues(backend).Set(float64(s))
}

// InitBackend sets a backend's breaker gauge to closed, so dashboards show
// every backend from the start and not only after its first state change.
func (p *Prometheus) InitBackend(backend string) {
	p.breaker.WithLabelValues(backend).Set(0)
}
