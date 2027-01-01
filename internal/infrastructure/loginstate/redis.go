// Package loginstate stores short-lived, shared authentication state.
package loginstate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var ErrUnavailable = errors.New("shared login state unavailable")

type Redis struct {
	client *redis.Client
	prefix string
}

func NewRedis(rawURL, prefix string) (*Redis, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("invalid Redis URL")
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return nil, errors.New("Redis key prefix is required")
	}
	options.DialTimeout = time.Second
	options.ReadTimeout = time.Second
	options.WriteTimeout = time.Second
	options.PoolTimeout = time.Second
	options.ContextTimeoutEnabled = true
	options.MaxRetries = -1
	return &Redis{client: redis.NewClient(options), prefix: prefix}, nil
}

func (s *Redis) Close() error { return s.client.Close() }

func (s *Redis) Ping(ctx context.Context) error {
	return stateError(s.client.Ping(ctx).Err())
}

// PingContext adapts Redis health checks to the shared dependency pinger
// contract used by Warehouse readiness.
func (s *Redis) PingContext(ctx context.Context) error { return s.Ping(ctx) }

func (s *Redis) key(scope, id string) string {
	return fmt.Sprintf("%s:%s:%x", s.prefix, scope, sha256.Sum256([]byte(id)))
}

func (s *Redis) Get(ctx context.Context, scope, id string) (string, error) {
	value, err := s.client.Get(ctx, s.key(scope, id)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return value, stateError(err)
}

func (s *Redis) Set(ctx context.Context, scope, id, value string, ttl time.Duration) error {
	if ttl <= 0 {
		return ErrUnavailable
	}
	return stateError(s.client.Set(ctx, s.key(scope, id), value, ttl).Err())
}

var fixedWindowCounter = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
if count == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return {count, redis.call('PTTL', KEYS[1])}
`)

// Allow consumes one request from a shared fixed-window bucket. The expiry is
// set atomically with the first increment, so all Warehouse nodes observe the
// same user limit without an in-memory fallback.
func (s *Redis) Allow(ctx context.Context, scope, id string, limit int64, window time.Duration) (bool, time.Duration, error) {
	if limit <= 0 || window <= 0 {
		return false, 0, ErrUnavailable
	}
	result, err := fixedWindowCounter.Run(ctx, s.client, []string{s.key(scope, id)}, max(int64(1), window.Milliseconds())).Int64Slice()
	if err != nil {
		return false, 0, stateError(err)
	}
	if len(result) != 2 || result[1] < 0 {
		return false, 0, ErrUnavailable
	}
	return result[0] <= limit, time.Duration(result[1]) * time.Millisecond, nil
}

// CompareAndSwap updates an exact value without extending its original TTL.
// An empty replacement deletes the matched value.
var compareAndSwap = redis.NewScript(`
if (redis.call('GET', KEYS[1]) or '') ~= ARGV[1] then return 0 end
if ARGV[3] then
  redis.call('PSETEX', KEYS[1], ARGV[3], ARGV[2])
  return 1
end
if ARGV[2] == '' then return redis.call('DEL', KEYS[1]) end
redis.call('SET', KEYS[1], ARGV[2], 'KEEPTTL')
return 1
`)

func (s *Redis) CompareAndSwap(ctx context.Context, scope, id, previous, next string) (bool, error) {
	value, err := compareAndSwap.Run(ctx, s.client, []string{s.key(scope, id)}, previous, next).Int()
	return value == 1, stateError(err)
}

// Replace sets a new TTL after verifying the previous value. An empty
// previous value matches an absent key.
func (s *Redis) Replace(ctx context.Context, scope, id, previous, next string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, ErrUnavailable
	}
	value, err := compareAndSwap.Run(ctx, s.client, []string{s.key(scope, id)}, previous, next, max(1, ttl.Milliseconds())).Int()
	return value == 1, stateError(err)
}

func stateError(err error) error {
	if err != nil {
		// Redis errors can include command arguments. Keep credentials and login
		// state out of logs and responses.
		return ErrUnavailable
	}
	return nil
}
