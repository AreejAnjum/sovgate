package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// The bucket update runs as one Lua script, so the read, refill and take are
// atomic even with many gateway replicas hitting the same key. The script
// uses the Redis server clock, which keeps replicas with skewed clocks from
// refilling buckets faster than intended.
var tokenBucket = redis.NewScript(`
local capacity = tonumber(ARGV[1])
local rate = capacity / 60000            -- tokens per millisecond
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local state = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(state[1])
local ts = tonumber(state[2])
if tokens == nil then
  tokens = capacity
  ts = now
end

tokens = math.min(capacity, tokens + math.max(0, now - ts) * rate)

local allowed = 0
local retry_ms = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  retry_ms = math.ceil((1 - tokens) / rate)
end

redis.call('HSET', KEYS[1], 'tokens', tokens, 'ts', now)
-- A full bucket carries no information, so let idle keys expire.
redis.call('PEXPIRE', KEYS[1], 61000)
return {allowed, math.floor(tokens), retry_ms}
`)

// Redis is a token bucket limiter shared by every gateway replica.
type Redis struct {
	client redis.UniversalClient
	prefix string
}

// NewRedis returns a limiter that stores buckets under prefix.
func NewRedis(client redis.UniversalClient, prefix string) *Redis {
	return &Redis{client: client, prefix: prefix}
}

// OpenRedis connects to url (redis://user:pass@host:port/db or rediss://).
func OpenRedis(ctx context.Context, url string) (*Redis, func(), error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	// Rate limiting sits on the request path: fail fast instead of making
	// every request wait for a slow Redis. The gateway allows the request
	// when the limiter errors.
	opts.DialTimeout = 2 * time.Second
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	client := redis.NewClient(opts)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("connect to redis: %w", err)
	}
	return NewRedis(client, "sovgate:rl:"), func() { _ = client.Close() }, nil
}

// Allow implements Limiter.
func (r *Redis) Allow(ctx context.Context, key string, rpm int) (Decision, error) {
	if rpm <= 0 {
		return Decision{Allowed: true}, nil
	}
	res, err := tokenBucket.Run(ctx, r.client, []string{r.prefix + key}, rpm).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("rate limit script: %w", err)
	}
	if len(res) != 3 {
		return Decision{}, fmt.Errorf("rate limit script returned %d values", len(res))
	}
	return Decision{
		Allowed:    res[0] == 1,
		Limit:      rpm,
		Remaining:  int(res[1]),
		RetryAfter: time.Duration(res[2]) * time.Millisecond,
	}, nil
}
