// Package upstream sends requests to model serving backends with failover.
package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Backend is one OpenAI-compatible endpoint, for example STACKIT AI Model
// Serving or a self hosted vLLM.
type Backend struct {
	Name    string
	BaseURL string // up to and including /v1
	APIKey  string
	Client  *http.Client
	Breaker *Breaker
}

// NewBackend builds a backend with its own connection pool and breaker.
// headerTimeout bounds how long we wait for the upstream to start answering;
// a streaming response can then run for as long as the client keeps reading.
func NewBackend(name, baseURL, apiKey string, headerTimeout time.Duration, breaker *Breaker) *Backend {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	transport.MaxIdleConnsPerHost = 64
	return &Backend{
		Name:    name,
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Client:  &http.Client{Transport: transport},
		Breaker: breaker,
	}
}

// Route maps a public model name to a backend and the model name that backend
// expects. Routes are tried in order.
type Route struct {
	Backend       *Backend
	UpstreamModel string
}

// Router holds the routes for every public model.
type Router struct {
	models map[string][]Route
	order  []string
	// OnAttempt is called after each upstream attempt, for metrics.
	OnAttempt func(backend string, status int, err error, took time.Duration)
}

// NewRouter returns an empty router.
func NewRouter() *Router {
	return &Router{models: map[string][]Route{}}
}

// Add registers routes for a public model name.
func (r *Router) Add(model string, routes ...Route) {
	if _, ok := r.models[model]; !ok {
		r.order = append(r.order, model)
	}
	r.models[model] = append(r.models[model], routes...)
}

// Models returns the public model names in registration order.
func (r *Router) Models() []string { return append([]string(nil), r.order...) }

// Has reports whether model is routable.
func (r *Router) Has(model string) bool { _, ok := r.models[model]; return ok }

// Backends returns every distinct backend, for health and metrics.
func (r *Router) Backends() []*Backend {
	seen := map[*Backend]bool{}
	var out []*Backend
	for _, m := range r.order {
		for _, rt := range r.models[m] {
			if !seen[rt.Backend] {
				seen[rt.Backend] = true
				out = append(out, rt.Backend)
			}
		}
	}
	return out
}

// Errors returned by Do.
var (
	ErrUnknownModel = errors.New("unknown model")
	ErrUnavailable  = errors.New("no backend available")
)

// Result is a response that is ready to be streamed to the client.
type Result struct {
	Response *http.Response
	Backend  string
	Attempts int
}

// Do sends the request to the first healthy backend for model and fails over
// to the next one on connection errors, 5xx and 429. Failover only happens
// before any byte reached the client, which is always true here because Do
// returns as soon as an upstream sent acceptable headers.
//
// body is called once per attempt with that backend's model name, so the
// forwarded request names the model the way each backend expects.
func (r *Router) Do(ctx context.Context, model, path string, body func(upstreamModel string) ([]byte, error)) (*Result, error) {
	routes, ok := r.models[model]
	if !ok {
		return nil, ErrUnknownModel
	}

	var lastResp *http.Response
	var lastErr error
	attempts := 0
	for _, rt := range routes {
		b := rt.Backend
		if !b.Breaker.Allow() {
			continue
		}
		attempts++
		payload, err := body(rt.UpstreamModel)
		if err != nil {
			b.Breaker.Release()
			return nil, err
		}

		start := time.Now()
		resp, err := b.send(ctx, path, payload) //nolint:bodyclose // handed to the caller or drained below
		took := time.Since(start)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		if r.OnAttempt != nil {
			r.OnAttempt(b.Name, status, err, took)
		}

		switch {
		case err != nil:
			if ctx.Err() != nil {
				// The client gave up; that says nothing about the backend.
				b.Breaker.Release()
				return nil, ctx.Err()
			}
			b.Breaker.Failure()
			lastErr = fmt.Errorf("%s: %w", b.Name, err)
		case status >= 500:
			b.Breaker.Failure()
			lastErr = fmt.Errorf("%s: status %d", b.Name, status)
		case status == http.StatusTooManyRequests:
			// Overloaded, not broken: try elsewhere but do not trip the breaker.
			b.Breaker.Release()
			lastErr = fmt.Errorf("%s: rate limited", b.Name)
		default:
			b.Breaker.Success()
			if lastResp != nil {
				drain(lastResp)
			}
			return &Result{Response: resp, Backend: b.Name, Attempts: attempts}, nil
		}

		if resp != nil {
			if lastResp != nil {
				drain(lastResp)
			}
			lastResp = resp
		}
	}

	if lastResp != nil {
		// Every backend failed but the last one answered: hand its error to
		// the client, it is more useful than a generic message.
		return &Result{Response: lastResp, Backend: "", Attempts: attempts}, nil
	}
	if lastErr == nil {
		return nil, ErrUnavailable
	}
	return nil, fmt.Errorf("%w: %w", ErrUnavailable, lastErr)
}

func (b *Backend) send(ctx context.Context, path string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if b.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	resp, err := b.Client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, fmt.Errorf("timeout waiting for response headers: %w", err)
		}
		return nil, err
	}
	return resp, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}
