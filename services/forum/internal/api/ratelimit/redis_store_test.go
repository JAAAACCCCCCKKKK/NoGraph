package ratelimit

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedisStore(t *testing.T, cfg Config) *redisStore {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return newRedisStore(client, cfg)
}

func TestRedisStoreAllowsUpToBurstThenRejects(t *testing.T) {
	s := newTestRedisStore(t, Config{RequestsPerSecond: 1, Burst: 3, IdleTTL: time.Minute})

	for i := 0; i < 3; i++ {
		allowed, _ := s.allow("k")
		if !allowed {
			t.Fatalf("request %d: expected allowed", i)
		}
	}

	allowed, retryAfter := s.allow("k")
	if allowed {
		t.Fatal("expected 4th request to be rejected")
	}
	if retryAfter <= 0 {
		t.Errorf("expected positive retryAfter, got %v", retryAfter)
	}
}

func TestRedisStoreKeysIndependently(t *testing.T) {
	s := newTestRedisStore(t, Config{RequestsPerSecond: 1, Burst: 1, IdleTTL: time.Minute})

	for _, key := range []string{"a", "b"} {
		allowed, _ := s.allow(key)
		if !allowed {
			t.Errorf("key %s: expected allowed", key)
		}
	}
}

func TestRedisStoreFailsOpenWhenRedisUnavailable(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close() // simulate Redis being down before any request is made

	s := newRedisStore(client, Config{RequestsPerSecond: 1, Burst: 1, IdleTTL: time.Minute})
	allowed, retryAfter := s.allow("k")
	if !allowed {
		t.Error("expected fail-open (allowed) when redis is unreachable")
	}
	if retryAfter != 0 {
		t.Errorf("expected zero retryAfter on fail-open, got %v", retryAfter)
	}
}
