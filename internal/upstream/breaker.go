package upstream

import (
	"sync"
	"time"
)

// State of a circuit breaker.
type State int

// Breaker states.
const (
	Closed   State = iota // healthy, requests flow
	Open                  // failing, requests skip this backend
	HalfOpen              // cooling down, one trial request decides
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	default:
		return "half_open"
	}
}

// Breaker stops sending traffic to a backend after Threshold consecutive
// failures, waits Cooldown, then lets a single trial request through. A
// success closes it again, a failure opens it for another Cooldown.
//
// Without it, every request during an outage would first wait for the dead
// backend to time out before failing over, and the dead backend would get
// hammered while it tries to come back.
type Breaker struct {
	Threshold int
	Cooldown  time.Duration

	mu        sync.Mutex
	state     State
	failures  int
	openedAt  time.Time
	trialBusy bool
	now       func() time.Time
	onChange  func(State)
}

// NewBreaker returns a closed breaker.
func NewBreaker(threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &Breaker{Threshold: threshold, Cooldown: cooldown, now: time.Now}
}

// OnChange registers fn to be called on every state change. fn runs while the
// breaker is locked and must not call back into it.
func (b *Breaker) OnChange(fn func(State)) {
	b.mu.Lock()
	b.onChange = fn
	b.mu.Unlock()
}

// Allow reports whether a request may go to the backend now. When it returns
// true for a half-open breaker the caller owns the trial and must report the
// result with Success or Failure.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.now().Sub(b.openedAt) < b.Cooldown {
			return false
		}
		b.set(HalfOpen)
		fallthrough
	default: // HalfOpen
		if b.trialBusy {
			return false
		}
		b.trialBusy = true
		return true
	}
}

// Success records a good response.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.trialBusy = false
	b.set(Closed)
}

// Failure records a failed request.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trialBusy = false
	if b.state == HalfOpen {
		b.openedAt = b.now()
		b.set(Open)
		return
	}
	b.failures++
	if b.failures >= b.Threshold && b.state == Closed {
		b.openedAt = b.now()
		b.set(Open)
	}
}

// Release gives back a half-open trial without a verdict, for example when
// the client went away before the backend answered.
func (b *Breaker) Release() {
	b.mu.Lock()
	b.trialBusy = false
	b.mu.Unlock()
}

// State returns the current state.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) set(s State) {
	if b.state == s {
		return
	}
	b.state = s
	if b.onChange != nil {
		b.onChange(s)
	}
}
