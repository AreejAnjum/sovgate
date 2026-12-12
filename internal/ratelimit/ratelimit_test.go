package ratelimit

import (
	"context"
	"testing"
	"time"
)

func TestBurstThenRefill(t *testing.T) {
	m := NewMemory()
	now := time.Unix(0, 0)
	m.now = func() time.Time { return now }
	ctx := context.Background()

	for i := 0; i < 60; i++ {
		d, _ := m.Allow(ctx, "k", 60)
		if !d.Allowed {
			t.Fatalf("request %d of the burst was refused", i)
		}
	}
	d, _ := m.Allow(ctx, "k", 60)
	if d.Allowed {
		t.Fatal("61st request in the same instant should be refused")
	}
	if d.RetryAfter <= 0 || d.RetryAfter > time.Second {
		t.Fatalf("RetryAfter = %v, want about one second at 60 rpm", d.RetryAfter)
	}

	now = now.Add(time.Second)
	if d, _ := m.Allow(ctx, "k", 60); !d.Allowed {
		t.Fatal("one token should have refilled after a second")
	}
	if d, _ := m.Allow(ctx, "k", 60); d.Allowed {
		t.Fatal("only one token should have refilled")
	}
}

func TestKeysAreIndependent(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()
	if d, _ := m.Allow(ctx, "a", 1); !d.Allowed {
		t.Fatal("first request for a refused")
	}
	if d, _ := m.Allow(ctx, "a", 1); d.Allowed {
		t.Fatal("second request for a allowed")
	}
	if d, _ := m.Allow(ctx, "b", 1); !d.Allowed {
		t.Fatal("b affected by a")
	}
}

func TestZeroMeansUnlimited(t *testing.T) {
	m := NewMemory()
	for i := 0; i < 1000; i++ {
		if d, _ := m.Allow(context.Background(), "k", 0); !d.Allowed {
			t.Fatal("rpm 0 must not limit")
		}
	}
}

func TestIdleBucketsEvicted(t *testing.T) {
	m := NewMemory()
	now := time.Unix(0, 0)
	m.now = func() time.Time { return now }
	ctx := context.Background()
	_, _ = m.Allow(ctx, "old", 10)
	now = now.Add(time.Hour)
	for i := 0; i < 1024; i++ {
		_, _ = m.Allow(ctx, "new", 1_000_000)
	}
	m.mu.Lock()
	_, ok := m.buckets["old"]
	m.mu.Unlock()
	if ok {
		t.Fatal("idle bucket was not evicted")
	}
}
