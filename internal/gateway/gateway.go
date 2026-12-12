// Package gateway is the public, OpenAI-compatible HTTP API.
//
// A chat request goes through these steps, each of which can stop it:
//
//	authenticate key -> rate limit -> parse -> model allowed? -> redact or block
//	-> reserve tokens -> forward with failover -> stream back -> settle tokens
//
// Prompt and completion text is never logged or stored. The audit trail keeps
// sizes, counters and which kinds of personal data were removed.
package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AreejAnjum/sovgate/internal/auth"
	"github.com/AreejAnjum/sovgate/internal/openai"
	"github.com/AreejAnjum/sovgate/internal/ratelimit"
	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// Options tune the gateway. Zero values get sensible defaults in New.
type Options struct {
	DefaultRPM       int   // used when a team has no own limit
	DefaultMaxTokens int   // reserved when a request does not set max_tokens
	MaxBodyBytes     int64 // request size limit
	MaxResponseBytes int64 // non-streaming upstream response size limit
}

// Gateway serves /v1.
type Gateway struct {
	auth    *auth.Authenticator
	limiter ratelimit.Limiter
	store   store.Store
	router  *upstream.Router
	obs     Observer
	log     *slog.Logger
	opts    Options
	now     func() time.Time
}

// New wires a Gateway.
func New(a *auth.Authenticator, l ratelimit.Limiter, s store.Store, r *upstream.Router, obs Observer, log *slog.Logger, opts Options) *Gateway {
	if opts.DefaultRPM == 0 {
		opts.DefaultRPM = 600
	}
	if opts.DefaultMaxTokens == 0 {
		opts.DefaultMaxTokens = 1024
	}
	if opts.MaxBodyBytes == 0 {
		opts.MaxBodyBytes = 4 << 20
	}
	if opts.MaxResponseBytes == 0 {
		opts.MaxResponseBytes = 16 << 20
	}
	if obs == nil {
		obs = Nop{}
	}
	return &Gateway{auth: a, limiter: l, store: s, router: r, obs: obs, log: log, opts: opts, now: time.Now}
}

// Handler returns the public routes with request ids and panic recovery.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	mux.HandleFunc("GET /v1/models", g.listModels)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "unknown endpoint")
	})
	return WithRequestID(Recover(g.log)(mux))
}

// request carries what we learn about one call, for the audit record.
type request struct {
	id         string
	started    time.Time
	principal  auth.Principal
	model      string
	stream     bool
	backend    string
	status     int
	reserved   int64
	prompt     int64
	completion int64
	estimated  bool
	redactions map[redact.Kind]int
	traceID    string
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	rq := &request{id: RequestID(r.Context()), started: g.now()}
	if sc := trace.SpanContextFromContext(r.Context()); sc.HasTraceID() {
		rq.traceID = sc.TraceID().String()
	}

	p, err := g.auth.Authenticate(r.Context(), auth.FromHeader(r.Header.Get("Authorization"), r.Header.Get("api-key")))
	if err != nil {
		if !errors.Is(err, auth.ErrUnauthorized) {
			g.log.Error("authenticate", "request_id", rq.id, "err", err)
			writeError(w, http.StatusServiceUnavailable, "server_error", "store_unavailable", "could not verify the API key, try again")
			return
		}
		g.obs.Rejected("", "unauthorized")
		writeError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "missing or invalid API key")
		return
	}
	rq.principal = p
	team := p.Team
	span := trace.SpanFromContext(r.Context())
	span.SetAttributes(attribute.String("sovgate.team", team.Name), attribute.String("sovgate.key_id", p.Key.ID))

	rpm := team.RequestsPerMinute
	if rpm == 0 {
		rpm = g.opts.DefaultRPM
	}
	dec, err := g.limiter.Allow(r.Context(), p.Key.ID, rpm)
	if err != nil {
		// A broken limiter should not take the gateway down with it.
		g.log.Warn("rate limiter unavailable, allowing request", "request_id", rq.id, "err", err)
		dec = ratelimit.Decision{Allowed: true}
	}
	if dec.Limit > 0 {
		w.Header().Set("X-RateLimit-Limit-Requests", strconv.Itoa(dec.Limit))
		w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(dec.Remaining))
	}
	if !dec.Allowed {
		g.obs.Rejected(team.Name, "rate_limited")
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(dec.RetryAfter.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded",
			fmt.Sprintf("request rate limit of %d per minute reached", dec.Limit))
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.opts.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "bad_body", "could not read request body")
		return
	}
	req, err := openai.ParseChatRequest(body)
	if err != nil {
		g.obs.Rejected(team.Name, "bad_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	rq.model, rq.stream = req.Model, req.Stream
	span.SetAttributes(attribute.String("sovgate.model", req.Model), attribute.Bool("sovgate.stream", req.Stream))

	if !g.router.Has(req.Model) {
		g.obs.Rejected(team.Name, "unknown_model")
		writeError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("model %q does not exist", req.Model))
		return
	}
	if !team.AllowsModel(req.Model) {
		g.obs.Rejected(team.Name, "model_not_allowed")
		writeError(w, http.StatusForbidden, "permission_error", "model_not_allowed", fmt.Sprintf("your team may not use model %q", req.Model))
		return
	}

	if ok := g.applyRedaction(w, req, rq); !ok {
		return
	}

	// Reserve before forwarding, so a team cannot overspend its budget by
	// sending many requests at once.
	promptEstimate := int64(openai.EstimateTokens(req.PromptChars()))
	maxOut := int64(req.MaxTokens)
	if maxOut == 0 {
		maxOut = int64(g.opts.DefaultMaxTokens)
	}
	rq.reserved = promptEstimate + maxOut
	period := store.Period(rq.started)
	if err := g.store.ReserveTokens(r.Context(), team.ID, period, rq.reserved, team.MonthlyTokenLimit); err != nil {
		rq.reserved = 0
		if errors.Is(err, store.ErrQuotaExceeded) {
			g.obs.Rejected(team.Name, "quota_exceeded")
			writeError(w, http.StatusTooManyRequests, "insufficient_quota", "quota_exceeded",
				"your team's monthly token budget is used up or too small for this request")
			return
		}
		g.log.Error("reserve tokens", "request_id", rq.id, "err", err)
		writeError(w, http.StatusServiceUnavailable, "server_error", "store_unavailable", "could not check the token budget, try again")
		return
	}
	// From here on every exit path must settle the reservation.
	defer g.finish(r.Context(), rq, period)

	if req.Stream {
		// Ask the upstream to send a final usage chunk, so streamed requests
		// are billed with real numbers instead of an estimate.
		if err := req.Set("stream_options", map[string]bool{"include_usage": true}); err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "internal", "could not prepare request")
			rq.status = http.StatusInternalServerError
			return
		}
	}

	res, err := g.router.Do(r.Context(), req.Model, "/chat/completions", func(upstreamModel string) ([]byte, error) {
		req.Model = upstreamModel
		return req.Body()
	})
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			rq.status = 499 // client closed request, nginx convention
		default:
			g.log.Warn("upstream unavailable", "request_id", rq.id, "model", rq.model, "err", err)
			rq.status = http.StatusBadGateway
			writeError(w, http.StatusBadGateway, "server_error", "upstream_unavailable", "no model backend is available right now")
		}
		return
	}
	rq.backend = res.Backend
	span.SetAttributes(attribute.String("sovgate.backend", res.Backend), attribute.Int("sovgate.attempts", res.Attempts))
	defer func() { _ = res.Response.Body.Close() }()

	w.Header().Set("X-Sovgate-Backend", res.Backend)
	if res.Response.StatusCode >= 300 {
		// Pass upstream errors through. They usually explain what is wrong
		// with the request (context too long, bad parameter).
		rq.status = res.Response.StatusCode
		g.copyBody(w, res.Response, rq)
		return
	}
	if req.Stream && isEventStream(res.Response) {
		g.stream(w, r, res, rq, promptEstimate)
		return
	}
	g.copyBody(w, res.Response, rq)
	if rq.prompt == 0 && rq.completion == 0 && rq.status < 300 {
		rq.prompt, rq.estimated = promptEstimate, true
	}
}

// applyRedaction rewrites or blocks the prompt according to the team policy.
// It returns false if it already answered the request.
func (g *Gateway) applyRedaction(w http.ResponseWriter, req *openai.ChatRequest, rq *request) bool {
	mode := rq.principal.Team.RedactionMode
	if mode == redact.ModeOff {
		return true
	}
	red := redact.New()
	for i := range req.Messages {
		if err := req.Messages[i].TextSegments(red.Redact); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
			return false
		}
	}
	rq.redactions = red.Counts()
	if red.Total() == 0 {
		return true
	}
	team := rq.principal.Team.Name
	for kind, n := range rq.redactions {
		g.obs.Redacted(team, kind, n)
	}
	if mode == redact.ModeBlock {
		g.obs.Rejected(team, "pii_blocked")
		g.audit(rq, http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "pii_detected",
			"the prompt contains personal data ("+kindList(rq.redactions)+") and your team's policy blocks it")
		return false
	}
	w.Header().Set("X-Sovgate-Redactions", strconv.Itoa(red.Total()))
	return true
}

func (g *Gateway) copyBody(w http.ResponseWriter, resp *http.Response, rq *request) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, g.opts.MaxResponseBytes+1))
	if err != nil || int64(len(body)) > g.opts.MaxResponseBytes {
		g.log.Warn("upstream response unreadable or too large", "request_id", rq.id, "err", err)
		rq.status = http.StatusBadGateway
		writeError(w, http.StatusBadGateway, "server_error", "bad_upstream_response", "the model backend sent an invalid response")
		return
	}
	if rq.status == 0 {
		rq.status = resp.StatusCode
	}
	if u, ok := openai.UsageFromBody(body); ok {
		rq.prompt, rq.completion = int64(u.PromptTokens), int64(u.CompletionTokens)
	}
	copyHeader(w.Header(), resp.Header, "Content-Type")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (g *Gateway) stream(w http.ResponseWriter, r *http.Request, res *upstream.Result, rq *request, promptEstimate int64) {
	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // stop nginx style proxies from buffering
	w.WriteHeader(http.StatusOK)
	rq.status = http.StatusOK

	reader := bufio.NewReaderSize(res.Response.Body, 32<<10)
	completionChars := 0
	sawUsage := false
	first := true
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if u, ok := openai.UsageFromSSELine(line); ok {
				rq.prompt, rq.completion = int64(u.PromptTokens), int64(u.CompletionTokens)
				sawUsage = true
			} else {
				completionChars += openai.CompletionCharsFromSSELine(line)
			}
			if _, werr := w.Write(line); werr != nil {
				rq.status = 499
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
			if first {
				g.obs.TimeToFirstByte(rq.model, rq.backend, g.now().Sub(rq.started))
				first = false
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				if r.Context().Err() != nil {
					rq.status = 499
				} else {
					g.log.Warn("upstream stream broke", "request_id", rq.id, "backend", rq.backend, "err", err)
				}
			}
			break
		}
	}
	if !sawUsage {
		rq.prompt = promptEstimate
		rq.completion = int64(openai.EstimateTokens(completionChars))
		rq.estimated = true
	}
}

// finish settles the token reservation and writes the audit record. It runs
// with a context that is not cancelled when the client disconnects, otherwise
// an impatient client would get its reserved tokens back for free.
func (g *Gateway) finish(ctx context.Context, rq *request, period string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	team := rq.principal.Team
	actual := rq.prompt + rq.completion
	if err := g.store.SettleTokens(ctx, team.ID, period, rq.reserved, actual); err != nil {
		g.log.Error("settle tokens", "request_id", rq.id, "team", team.Name, "err", err)
	}
	took := g.now().Sub(rq.started)
	if err := g.store.RecordUsage(ctx, store.UsageEvent{
		RequestID:        rq.id,
		TeamID:           team.ID,
		KeyID:            rq.principal.Key.ID,
		Model:            rq.model,
		Backend:          rq.backend,
		Status:           rq.status,
		PromptTokens:     rq.prompt,
		CompletionTokens: rq.completion,
		Estimated:        rq.estimated,
		Redactions:       total(rq.redactions),
		Latency:          took,
		CreatedAt:        rq.started.UTC(),
	}); err != nil {
		g.log.Error("record usage", "request_id", rq.id, "err", err)
	}
	g.obs.Request(team.Name, rq.model, rq.backend, rq.status, rq.stream, took)
	g.obs.Tokens(team.Name, rq.model, rq.prompt, rq.completion, rq.estimated)
	g.audit(rq, rq.status)
}

func (g *Gateway) audit(rq *request, status int) {
	attrs := []any{
		"request_id", rq.id,
		"team", rq.principal.Team.Name,
		"key_id", rq.principal.Key.ID,
		"model", rq.model,
		"backend", rq.backend,
		"stream", rq.stream,
		"status", status,
		"prompt_tokens", rq.prompt,
		"completion_tokens", rq.completion,
		"estimated", rq.estimated,
		"duration_ms", g.now().Sub(rq.started).Milliseconds(),
	}
	if len(rq.redactions) > 0 {
		attrs = append(attrs, "redacted", kindList(rq.redactions))
	}
	if rq.traceID != "" {
		attrs = append(attrs, "trace_id", rq.traceID)
	}
	g.log.Info("chat completion", attrs...)
}

func (g *Gateway) listModels(w http.ResponseWriter, r *http.Request) {
	p, err := g.auth.Authenticate(r.Context(), auth.FromHeader(r.Header.Get("Authorization"), r.Header.Get("api-key")))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "missing or invalid API key")
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}
	for _, m := range g.router.Models() {
		if p.Team.AllowsModel(m) {
			out.Data = append(out.Data, model{ID: m, Object: "model", OwnedBy: "sovgate"})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func isEventStream(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

func copyHeader(dst, src http.Header, keys ...string) {
	for _, k := range keys {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(openai.ErrorBody(typ, code, msg))
}

func kindList(m map[redact.Kind]int) string {
	kinds := make([]string, 0, len(m))
	for k, n := range m {
		kinds = append(kinds, fmt.Sprintf("%s=%d", k, n))
	}
	sort.Strings(kinds)
	return strings.Join(kinds, ",")
}

func total(m map[redact.Kind]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
