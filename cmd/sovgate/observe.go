package main

import "net/http"

// tracing wraps the public handler with OpenTelemetry once it is configured.
func tracing(h http.Handler) http.Handler { return h }
