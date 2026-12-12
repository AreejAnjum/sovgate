package ratelimit

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func openTestRedis(t *testing.T) *Redis {
	t.Helper()
	url := os.Getenv("SOVGATE_TEST_REDIS_URL")
	if url == "" {
		t.Skip("SOVGATE_TEST_REDIS_URL not set")
	}
	r, closeFn, err := OpenRedis(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	// Each test gets its own key space.
	r.prefix = fmt.Sprintf("sovgate:test:%s:%d:", t.Name(), time.Now().UnixNano())
	return r
}

func TestRedisBurstThenRefuse(t *testing.T) {
	r := openTestRedis(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		d, err := r.Allow(ctx, "k", 5)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Allowed {
			t.Fatalf("request %d refused", i)
		}
	}
	d, err := r.Allow(ctx, "k", 5)
	if err != nil {
		t.Fatal(err)
	}
	if d.Allowed || d.RetryAfter <= 0 || d.RetryAfter > 12*time.Second {
		t.Fatalf("6th request: %+v, want refused with a retry of at most 12s at 5 rpm", d)
	}
	if d, _ := r.Allow(ctx, "other", 5); !d.Allowed {
		t.Fatal("keys are not independent")
	}
}

// Two limiters on the same Redis behave like two gateway replicas: together
// they must not let more than the limit through.
func TestRedisSharedAcrossReplicas(t *testing.T) {
	a := openTestRedis(t)
	b := NewRedis(a.client, a.prefix)
	ctx := context.Background()

	var mu sync.Mutex
	allowed := 0
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		lim := a
		if i%2 == 1 {
			lim = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := lim.Allow(ctx, "shared", 20)
			if err != nil {
				t.Error(err)
				return
			}
			if d.Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	// The bucket refills by 20/60 per second, so allow one extra token if the
	// test happened to run across a refill.
	if allowed < 20 || allowed > 21 {
		t.Fatalf("allowed %d of 40 at 20 rpm across two replicas", allowed)
	}
}
