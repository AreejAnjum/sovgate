package main

import (
	"net/http"
	"time"

	"github.com/AreejAnjum/sovgate/internal/gateway"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// observer is what main needs beyond gateway.Observer. It is satisfied by a
// no-op for now and by the Prometheus collector once metrics are wired in.
type observer interface {
	gateway.Observer
	UpstreamAttempt(backend string, status int, err error, took time.Duration)
	BreakerState(backend string, s upstream.State)
}

type nopObserver struct{ gateway.Nop }

func (nopObserver) UpstreamAttempt(string, int, error, time.Duration) {}
func (nopObserver) BreakerState(string, upstream.State)               {}

func newObserver() observer { return nopObserver{} }

func mountMetrics(*http.ServeMux) {}

func tracing(h http.Handler) http.Handler { return h }
