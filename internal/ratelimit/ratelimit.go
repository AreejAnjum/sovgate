// Package ratelimit limits requests per API key with a token bucket.
//
// Each key gets a bucket that holds up to rpm tokens and refills at rpm/60 per
// second, so a team can burst its whole minute at once and then continues at
// the steady rate. The in-memory limiter is per replica; the Redis limiter
// shares buckets between replicas so the limit holds for the whole fleet.
package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"
)

// Decision is the outcome of one Allow call.
type Decision struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration // set when Allowed is false
}

// Limiter is implemented by Memory and Redis.
type Limiter interface {
	Allow(ctx context.Context, key string, rpm int) (Decision, error)
}

// Memory is a per process token bucket limiter.
type Memory struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time
	calls   int
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewMemory returns an empty in-memory limiter.
func NewMemory() *Memory {
	return &Memory{buckets: map[string]*bucket{}, now: time.Now}
}

// Allow takes one token from key's bucket if there is one.
func (m *Memory) Allow(_ context.Context, key string, rpm int) (Decision, error) {
	if rpm <= 0 {
		return Decision{Allowed: true}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	capacity := float64(rpm)
	rate := capacity / 60 // tokens per second

	b, ok := m.buckets[key]
	if !ok {
		b = &bucket{tokens: capacity, last: now}
		m.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+elapsed*rate)
		b.last = now
	}

	m.calls++
	if m.calls%1024 == 0 {
		m.evictIdle(now)
	}

	if b.tokens >= 1 {
		b.tokens--
		return Decision{Allowed: true, Limit: rpm, Remaining: int(b.tokens)}, nil
	}
	wait := time.Duration((1 - b.tokens) / rate * float64(time.Second))
	return Decision{Allowed: false, Limit: rpm, RetryAfter: wait}, nil
}

// evictIdle forgets buckets that have been idle long enough to be full again,
// so memory does not grow with every key ever seen.
func (m *Memory) evictIdle(now time.Time) {
	for k, b := range m.buckets {
		if now.Sub(b.last) > 2*time.Minute {
			delete(m.buckets, k)
		}
	}
}
