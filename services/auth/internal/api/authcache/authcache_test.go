package authcache

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func newTestCache(t *testing.T) *Cache {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return New(client, time.Minute)
}

func TestValidPermissionName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"tokens.revoke", true},
		{"tokens.immune", true},
		{"true", true},  // only the all-caps sentinels are reserved
		{"false", true}, // only the all-caps sentinels are reserved
		{"True", true},
		{"", false},
		{"TRUE", false},
		{"FALSE", false},
	}
	for _, tc := range cases {
		if got := ValidPermissionName(tc.name); got != tc.want {
			t.Errorf("ValidPermissionName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGetMissesOnEmptyCache(t *testing.T) {
	c := newTestCache(t)
	if _, ok := c.Get(context.Background(), "nonexistent"); ok {
		t.Error("expected a miss for a key that was never set")
	}
}

func TestSetThenGetRoundTrips(t *testing.T) {
	c := newTestCache(t)
	tokenID, userID := uuid.New(), uuid.New()
	want := Entry{
		TokenID:     tokenID,
		UserID:      userID,
		Permissions: map[string]bool{"tokens.revoke": true, "tokens.immune": true},
		Valid:       true,
	}

	c.Set(context.Background(), "hash1", want)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a hit after Set")
	}
	if got.TokenID != tokenID {
		t.Errorf("TokenID = %v, want %v", got.TokenID, tokenID)
	}
	if got.UserID != userID {
		t.Errorf("UserID = %v, want %v", got.UserID, userID)
	}
	if !got.Valid {
		t.Error("expected Valid = true")
	}
	if len(got.Permissions) != 2 || !got.Permissions["tokens.revoke"] || !got.Permissions["tokens.immune"] {
		t.Errorf("Permissions = %v, want %v", got.Permissions, want.Permissions)
	}
}

func TestSetWithNoPermissionsStillRoundTrips(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{TokenID: uuid.New(), UserID: uuid.New(), Permissions: map[string]bool{}, Valid: true}

	c.Set(context.Background(), "hash1", entry)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a hit after Set")
	}
	if len(got.Permissions) != 0 {
		t.Errorf("expected no permissions, got %v", got.Permissions)
	}
}

func TestSetDropsReservedPermissionNames(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true, validTrue: true, validFalse: true},
		Valid:       true,
	}

	c.Set(context.Background(), "hash1", entry)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a hit after Set")
	}
	if len(got.Permissions) != 1 || !got.Permissions["tokens.revoke"] {
		t.Errorf("expected only the legitimate permission to survive, got %v", got.Permissions)
	}
	if !got.Valid {
		t.Error("the reserved-name permissions must not have corrupted the valid flag")
	}
}

func TestInvalidateCreatesATombstoneWithoutAPriorSet(t *testing.T) {
	c := newTestCache(t)

	c.Invalidate(context.Background(), "never-cached")

	got, ok := c.Get(context.Background(), "never-cached")
	if !ok {
		t.Fatal("expected Invalidate to create a retrievable entry on its own")
	}
	if got.Valid {
		t.Error("expected the tombstone entry to be invalid")
	}
}

func TestInvalidateOverridesAnExistingValidEntry(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
	}
	c.Set(context.Background(), "hash1", entry)

	c.Invalidate(context.Background(), "hash1")

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Valid {
		t.Error("expected Invalidate to flip valid to false")
	}
	// The rest of the entry surviving is incidental, not load-bearing: once
	// Valid is false, callers must reject before looking at anything else.
	if got.TokenID != entry.TokenID {
		t.Errorf("TokenID = %v, want %v", got.TokenID, entry.TokenID)
	}
}

func TestSetOverwritesAPriorEntryCompletely(t *testing.T) {
	c := newTestCache(t)
	first := Entry{TokenID: uuid.New(), UserID: uuid.New(), Permissions: map[string]bool{"a": true, "b": true}, Valid: true}
	c.Set(context.Background(), "hash1", first)

	second := Entry{TokenID: uuid.New(), UserID: uuid.New(), Permissions: map[string]bool{"c": true}, Valid: true}
	c.Set(context.Background(), "hash1", second)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a hit")
	}
	if got.TokenID != second.TokenID || got.UserID != second.UserID {
		t.Error("expected the second Set to fully replace the first entry's identity")
	}
	if len(got.Permissions) != 1 || !got.Permissions["c"] {
		t.Errorf("expected only the second entry's permissions to remain, got %v", got.Permissions)
	}
}

// TestSetDoesNotResurrectAConcurrentInvalidation reproduces the cache-aside
// repopulation race against revocation: a request that missed the cache reads
// a still-valid credential from the database, a revocation lands and flips
// the cache entry to invalid, and only then does the first request's
// cache-fill write complete. The stale "valid" write must not resurrect the
// entry Invalidate already marked FALSE.
func TestSetDoesNotResurrectAConcurrentInvalidation(t *testing.T) {
	c := newTestCache(t)

	staleEntry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
	}

	// Revocation runs first (it raced ahead of the in-flight database read),
	// then the stale cache-fill from the request that started before it
	// finally completes.
	c.Invalidate(context.Background(), "hash1")
	c.Set(context.Background(), "hash1", staleEntry)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Valid {
		t.Error("Set overwrote a revocation with a stale valid entry - a revoked credential would keep working for a full TTL")
	}
}

// TestFillLosesToConcurrentInvalidate reproduces the cache-aside repopulation
// race: a request that missed the cache and read a still-valid credential
// from the database must not resurrect a token as valid if revocation ran
// while that database read was in flight. The interleaving is driven
// explicitly (fill begins, Invalidate lands, fill completes) rather than via
// goroutines, since the bug is about command ordering, not timing.
func TestFillLosesToConcurrentInvalidate(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
	}

	// Revocation runs and flips the cache to invalid while request A's
	// database read (which already observed the token as valid) is still in
	// flight.
	c.Invalidate(context.Background(), "hash1")

	// Request A's stale fill completes after the invalidation and tries to
	// write its now-outdated "valid" result over it.
	c.Set(context.Background(), "hash1", entry)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Valid {
		t.Error("a stale cache-fill overwrote a concurrent revocation; the invalidation must win")
	}
}

func TestNilCacheIsANoOp(t *testing.T) {
	var c *Cache
	if _, ok := c.Get(context.Background(), "x"); ok {
		t.Error("expected a nil *Cache to always miss")
	}
	// Must not panic.
	c.Set(context.Background(), "x", Entry{Valid: true})
	c.Invalidate(context.Background(), "x")
}

func TestCacheWithNilClientIsANoOp(t *testing.T) {
	c := New(nil, time.Minute)
	if _, ok := c.Get(context.Background(), "x"); ok {
		t.Error("expected a Cache with a nil Client to always miss")
	}
	c.Set(context.Background(), "x", Entry{Valid: true})
	c.Invalidate(context.Background(), "x")
}

func TestGetFailsOpenWhenRedisUnavailable(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	c := New(client, time.Minute)
	mr.Close()

	if _, ok := c.Get(context.Background(), "x"); ok {
		t.Error("expected a miss when redis is unreachable")
	}
}
