// Package auth issues and checks team API keys.
//
// A key looks like sg_<id>_<secret>. The id is public and indexes the key in
// the store, the secret is 32 random bytes and only its SHA-256 hash is kept.
// A slow hash like bcrypt is not needed here: the secret has 256 bits of
// entropy, so there is nothing to brute force, and API keys are checked on
// every request where bcrypt's cost would show up in latency.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/AreejAnjum/sovgate/internal/store"
)

const prefix = "sg_"

// ErrUnauthorized covers every failure: missing header, bad format, unknown
// id, wrong secret, revoked key. Callers must not tell them apart in responses.
var ErrUnauthorized = errors.New("invalid API key")

// NewKey returns a fresh plaintext key, its public id and the hash to store.
func NewKey() (plaintext, id string, hash []byte, err error) {
	idBytes := make([]byte, 6)
	secret := make([]byte, 32)
	if _, err = rand.Read(idBytes); err != nil {
		return "", "", nil, err
	}
	if _, err = rand.Read(secret); err != nil {
		return "", "", nil, err
	}
	id = hex.EncodeToString(idBytes)
	s := base64.RawURLEncoding.EncodeToString(secret)
	sum := sha256.Sum256([]byte(s))
	return prefix + id + "_" + s, id, sum[:], nil
}

// NewID returns a random hex id for teams and other resources.
func NewID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// parse splits a key into id and hashed secret.
func parse(key string) (id string, hash []byte, ok bool) {
	rest, found := strings.CutPrefix(key, prefix)
	if !found {
		return "", nil, false
	}
	id, secret, found := strings.Cut(rest, "_")
	if !found || len(id) != 12 || len(secret) < 40 {
		return "", nil, false
	}
	sum := sha256.Sum256([]byte(secret))
	return id, sum[:], true
}

// FromHeader extracts the key from "Authorization: Bearer ..." or "api-key"
// (the Azure OpenAI style header some SDKs send).
func FromHeader(authorization, apiKey string) string {
	if v, ok := strings.CutPrefix(authorization, "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(apiKey)
}

// Principal is who is calling.
type Principal struct {
	Team store.Team
	Key  store.Key
}

// Authenticator resolves keys to principals with a short lived cache, so a
// busy gateway does not read the same key and team rows on every request.
// The cost is that revoking a key takes up to TTL to take effect on every
// replica; the admin API documents this.
type Authenticator struct {
	store store.Store
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	p       Principal
	expires time.Time
}

const maxCacheEntries = 10_000

// NewAuthenticator returns an Authenticator. A ttl of 0 disables caching.
func NewAuthenticator(s store.Store, ttl time.Duration) *Authenticator {
	return &Authenticator{store: s, ttl: ttl, now: time.Now, cache: map[string]cached{}}
}

// Authenticate checks key and returns the principal.
func (a *Authenticator) Authenticate(ctx context.Context, key string) (Principal, error) {
	id, hash, ok := parse(key)
	if !ok {
		return Principal{}, ErrUnauthorized
	}

	if p, ok := a.lookup(id); ok {
		if subtle.ConstantTimeCompare(p.Key.Hash, hash) != 1 {
			return Principal{}, ErrUnauthorized
		}
		return p, nil
	}

	k, err := a.store.GetKey(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return Principal{}, ErrUnauthorized
	}
	if err != nil {
		return Principal{}, err
	}
	if subtle.ConstantTimeCompare(k.Hash, hash) != 1 || !k.Active() {
		return Principal{}, ErrUnauthorized
	}
	t, err := a.store.GetTeam(ctx, k.TeamID)
	if errors.Is(err, store.ErrNotFound) {
		return Principal{}, ErrUnauthorized
	}
	if err != nil {
		return Principal{}, err
	}
	p := Principal{Team: t, Key: k}
	a.remember(id, p)
	return p, nil
}

// Forget drops a key from this replica's cache, used right after a revoke or
// a team update made through this replica.
func (a *Authenticator) Forget(keyID string) {
	a.mu.Lock()
	delete(a.cache, keyID)
	a.mu.Unlock()
}

// ForgetTeam drops every cached key of a team.
func (a *Authenticator) ForgetTeam(teamID string) {
	a.mu.Lock()
	for id, c := range a.cache {
		if c.p.Team.ID == teamID {
			delete(a.cache, id)
		}
	}
	a.mu.Unlock()
}

func (a *Authenticator) lookup(id string) (Principal, bool) {
	if a.ttl <= 0 {
		return Principal{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.cache[id]
	if !ok || a.now().After(c.expires) {
		return Principal{}, false
	}
	return c.p, true
}

func (a *Authenticator) remember(id string, p Principal) {
	if a.ttl <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.cache) >= maxCacheEntries {
		// Crude but bounded: drop everything that expired, and if that is not
		// enough start over. Keys are cheap to look up again.
		now := a.now()
		for k, c := range a.cache {
			if now.After(c.expires) {
				delete(a.cache, k)
			}
		}
		if len(a.cache) >= maxCacheEntries {
			a.cache = map[string]cached{}
		}
	}
	a.cache[id] = cached{p: p, expires: a.now().Add(a.ttl)}
}
