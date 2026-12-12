package gateway

import (
	"time"

	"github.com/AreejAnjum/sovgate/internal/redact"
)

// Observer receives the numbers the gateway produces. The Prometheus
// implementation lives in internal/metrics; tests use Nop or a recorder.
type Observer interface {
	// Request is called once per finished chat request.
	Request(team, model, backend string, status int, stream bool, took time.Duration)
	// Tokens is called with the tokens booked for a request.
	Tokens(team, model string, prompt, completion int64, estimated bool)
	// Redacted is called with the number of values of a kind that were removed.
	Redacted(team string, kind redact.Kind, n int)
	// Rejected is called when the gateway refuses a request itself.
	Rejected(team, reason string)
	// TimeToFirstByte is called for streaming responses when the first chunk
	// from the upstream reaches the client.
	TimeToFirstByte(model, backend string, took time.Duration)
}

// Nop discards everything.
type Nop struct{}

// Request implements Observer.
func (Nop) Request(string, string, string, int, bool, time.Duration) {}

// Tokens implements Observer.
func (Nop) Tokens(string, string, int64, int64, bool) {}

// Redacted implements Observer.
func (Nop) Redacted(string, redact.Kind, int) {}

// Rejected implements Observer.
func (Nop) Rejected(string, string) {}

// TimeToFirstByte implements Observer.
func (Nop) TimeToFirstByte(string, string, time.Duration) {}
