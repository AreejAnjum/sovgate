// Package storetest is a contract test suite that every store.Store
// implementation must pass. The PostgreSQL store runs it against a real
// database in CI, the memory store runs it on every go test.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/store"
)

// Run executes the suite. newStore must return an empty store for each call.
func Run(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Run("teams", func(t *testing.T) { testTeams(t, newStore(t)) })
	t.Run("keys", func(t *testing.T) { testKeys(t, newStore(t)) })
	t.Run("quota", func(t *testing.T) { testQuota(t, newStore(t)) })
	t.Run("quota is atomic under concurrency", func(t *testing.T) { testQuotaConcurrent(t, newStore(t)) })
	t.Run("usage summary", func(t *testing.T) { testUsage(t, newStore(t)) })
}

var idSeq struct {
	sync.Mutex
	n int
}

func id(prefix string) string {
	idSeq.Lock()
	defer idSeq.Unlock()
	idSeq.n++
	return fmt.Sprintf("%s%08d", prefix, idSeq.n)
}

func mustTeam(t *testing.T, s store.Store, name string, limit int64) store.Team {
	t.Helper()
	team, err := s.CreateTeam(context.Background(), store.Team{
		ID: id("t"), Name: name, MonthlyTokenLimit: limit, RedactionMode: redact.ModeRedact,
	})
	if err != nil {
		t.Fatalf("create team: %v", err)
	}
	return team
}

func testTeams(t *testing.T, s store.Store) {
	ctx := context.Background()
	a := mustTeam(t, s, "search", 1000)
	if _, err := s.CreateTeam(ctx, store.Team{ID: id("t"), Name: "Search", RedactionMode: redact.ModeOff}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate name (case insensitive): want ErrConflict, got %v", err)
	}
	got, err := s.GetTeam(ctx, a.ID)
	if err != nil || got.Name != "search" || got.MonthlyTokenLimit != 1000 || got.CreatedAt.IsZero() {
		t.Fatalf("get team = %+v, %v", got, err)
	}
	if _, err := s.GetTeam(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing team: %v", err)
	}

	got.MonthlyTokenLimit = 5
	got.RedactionMode = redact.ModeBlock
	got.AllowedModels = []string{"small"}
	got.Name = "renamed"
	upd, err := s.UpdateTeam(ctx, got)
	if err != nil {
		t.Fatal(err)
	}
	if upd.Name != "search" || upd.MonthlyTokenLimit != 5 || upd.RedactionMode != redact.ModeBlock || !upd.AllowsModel("small") || upd.AllowsModel("big") {
		t.Fatalf("update = %+v", upd)
	}
	if _, err := s.UpdateTeam(ctx, store.Team{ID: "missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}

	mustTeam(t, s, "analytics", 0)
	list, err := s.ListTeams(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "analytics" {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func testKeys(t *testing.T, s store.Store) {
	ctx := context.Background()
	team := mustTeam(t, s, "keys", 0)
	k, err := s.CreateKey(ctx, store.Key{ID: id("k"), TeamID: team.ID, Name: "ci", Hash: []byte("h1")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateKey(ctx, store.Key{ID: id("k"), TeamID: "missing", Hash: []byte("h")}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("key for missing team: %v", err)
	}
	got, err := s.GetKey(ctx, k.ID)
	if err != nil || string(got.Hash) != "h1" || !got.Active() {
		t.Fatalf("get key = %+v, %v", got, err)
	}
	if err := s.RevokeKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetKey(ctx, k.ID)
	if got.Active() {
		t.Fatal("key still active after revoke")
	}
	first := *got.RevokedAt
	if err := s.RevokeKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetKey(ctx, k.ID)
	if !got.RevokedAt.Equal(first) {
		t.Fatal("second revoke changed timestamp")
	}
	if err := s.RevokeKey(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke missing: %v", err)
	}
	keys, err := s.ListKeys(ctx, team.ID)
	if err != nil || len(keys) != 1 {
		t.Fatalf("list keys = %v, %v", keys, err)
	}
}

func testQuota(t *testing.T, s store.Store) {
	ctx := context.Background()
	team := mustTeam(t, s, "quota", 100)
	p := store.Period(time.Now())

	if err := s.ReserveTokens(ctx, team.ID, p, 60, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveTokens(ctx, team.ID, p, 50, 100); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("over budget: want ErrQuotaExceeded, got %v", err)
	}
	// The request used less than it reserved: the rest goes back.
	if err := s.SettleTokens(ctx, team.ID, p, 60, 20); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveTokens(ctx, team.ID, p, 80, 100); err != nil {
		t.Fatalf("budget should have room again: %v", err)
	}
	if err := s.SettleTokens(ctx, team.ID, p, 80, 95); err != nil {
		t.Fatal(err)
	}
	sum, err := s.UsageSummary(ctx, team.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Used != 115 || sum.Reserved != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	// Unlimited teams never hit the quota.
	if err := s.ReserveTokens(ctx, team.ID, p, 1<<40, 0); err != nil {
		t.Fatalf("limit 0 must be unlimited: %v", err)
	}
	// A new month starts empty.
	if err := s.ReserveTokens(ctx, team.ID, "2099-01", 100, 100); err != nil {
		t.Fatalf("new period: %v", err)
	}
}

func testQuotaConcurrent(t *testing.T, s store.Store) {
	ctx := context.Background()
	team := mustTeam(t, s, "race", 1000)
	p := store.Period(time.Now())

	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.ReserveTokens(ctx, team.ID, p, 100, 1000); err == nil {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if granted != 10 {
		t.Fatalf("granted %d reservations of 100 against a limit of 1000, want exactly 10", granted)
	}
}

func testUsage(t *testing.T, s store.Store) {
	ctx := context.Background()
	team := mustTeam(t, s, "usage", 0)
	now := time.Now().UTC()
	for _, e := range []store.UsageEvent{
		{RequestID: "r1", TeamID: team.ID, KeyID: "k", Model: "small", Backend: "a", Status: 200, PromptTokens: 10, CompletionTokens: 5, CreatedAt: now},
		{RequestID: "r2", TeamID: team.ID, KeyID: "k", Model: "small", Backend: "b", Status: 200, PromptTokens: 1, CompletionTokens: 1, CreatedAt: now},
		{RequestID: "r3", TeamID: team.ID, KeyID: "k", Model: "big", Backend: "a", Status: 502, CreatedAt: now},
		{RequestID: "r4", TeamID: team.ID, KeyID: "k", Model: "big", Backend: "a", Status: 200, PromptTokens: 7, CreatedAt: now.AddDate(0, -2, 0)},
	} {
		if err := s.RecordUsage(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := s.UsageSummary(ctx, team.ID, store.Period(now))
	if err != nil {
		t.Fatal(err)
	}
	small, big := sum.ByModel["small"], sum.ByModel["big"]
	if small.Requests != 2 || small.PromptTokens != 11 || small.CompletionTokens != 6 || big.Requests != 1 || big.PromptTokens != 0 {
		t.Fatalf("by model = %+v", sum.ByModel)
	}
	if _, err := s.UsageSummary(ctx, "missing", store.Period(now)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing team summary: %v", err)
	}
}
