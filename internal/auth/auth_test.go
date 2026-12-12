package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/AreejAnjum/sovgate/internal/store"
)

func setup(t *testing.T, ttl time.Duration) (*Authenticator, store.Store, string, store.Key) {
	t.Helper()
	ctx := context.Background()
	s := store.NewMemory()
	team, err := s.CreateTeam(ctx, store.Team{ID: "team1", Name: "search"})
	if err != nil {
		t.Fatal(err)
	}
	plain, id, hash, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.CreateKey(ctx, store.Key{ID: id, TeamID: team.ID, Hash: hash})
	if err != nil {
		t.Fatal(err)
	}
	return NewAuthenticator(s, ttl), s, plain, k
}

func TestNewKeyFormat(t *testing.T) {
	plain, id, hash, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, "sg_"+id+"_") || len(hash) != 32 {
		t.Fatalf("unexpected key %q id %q", plain, id)
	}
	gotID, gotHash, ok := parse(plain)
	if !ok || gotID != id || string(gotHash) != string(hash) {
		t.Fatal("parse does not round trip")
	}
}

func TestAuthenticate(t *testing.T) {
	a, _, plain, _ := setup(t, 0)
	ctx := context.Background()

	p, err := a.Authenticate(ctx, plain)
	if err != nil || p.Team.Name != "search" {
		t.Fatalf("valid key: %+v %v", p, err)
	}

	bad := []string{
		"",
		"sk-openai-style",
		plain[:len(plain)-1] + "x",      // wrong secret
		"sg_000000000000_" + plain[16:], // unknown id
	}
	for _, k := range bad {
		if _, err := a.Authenticate(ctx, k); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%q: want ErrUnauthorized, got %v", k, err)
		}
	}
}

func TestRevokedKeyRejectedAfterForget(t *testing.T) {
	a, s, plain, k := setup(t, time.Minute)
	ctx := context.Background()
	if _, err := a.Authenticate(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	// Still cached on this replica until the entry expires or is forgotten.
	if _, err := a.Authenticate(ctx, plain); err != nil {
		t.Fatalf("cached key should still work: %v", err)
	}
	a.Forget(k.ID)
	if _, err := a.Authenticate(ctx, plain); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked key accepted: %v", err)
	}
}

func TestCacheExpires(t *testing.T) {
	a, s, plain, k := setup(t, time.Minute)
	now := time.Now()
	a.now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := a.Authenticate(ctx, plain); err != nil {
		t.Fatal(err)
	}
	_ = s.RevokeKey(ctx, k.ID)
	now = now.Add(2 * time.Minute)
	if _, err := a.Authenticate(ctx, plain); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expired cache entry was used")
	}
}

func TestCachedWrongSecretRejected(t *testing.T) {
	a, _, plain, _ := setup(t, time.Minute)
	ctx := context.Background()
	if _, err := a.Authenticate(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, plain[:len(plain)-2]+"zz"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("wrong secret accepted from cache")
	}
}

func TestFromHeader(t *testing.T) {
	if FromHeader("Bearer sg_x", "") != "sg_x" || FromHeader("", " sg_y ") != "sg_y" || FromHeader("Basic abc", "") != "" {
		t.Fatal("header parsing changed")
	}
}
