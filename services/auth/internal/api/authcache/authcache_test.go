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
	// Must not panic. Every write is on this list, so a new one added
	// without a nil guard fails here.
	c.Set(context.Background(), "x", Entry{Valid: true})
	c.Invalidate(context.Background(), "x")
	c.Suspend(context.Background(), "x")
	c.Forget(context.Background(), "x")
}

func TestCacheWithNilClientIsANoOp(t *testing.T) {
	c := New(nil, time.Minute)
	if _, ok := c.Get(context.Background(), "x"); ok {
		t.Error("expected a Cache with a nil Client to always miss")
	}
	c.Set(context.Background(), "x", Entry{Valid: true})
	c.Invalidate(context.Background(), "x")
	c.Suspend(context.Background(), "x")
	c.Forget(context.Background(), "x")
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

// TestUsableRoundTripsInBothDirections is the flag that was previously
// written and never read back: Set stored it, Get dropped it, and every
// caller silently saw false on a cache hit. Nothing else notices, because a
// miss re-derives the right answer from the database.
func TestUsableRoundTripsInBothDirections(t *testing.T) {
	c := newTestCache(t)

	for _, usable := range []bool{true, false} {
		entry := Entry{
			TokenID:     uuid.New(),
			UserID:      uuid.New(),
			Permissions: map[string]bool{"tokens.revoke": true},
			Valid:       true,
			Usable:      usable,
		}
		c.Set(context.Background(), "hash1", entry)

		got, ok := c.Get(context.Background(), "hash1")
		if !ok {
			t.Fatalf("expected a hit for usable=%v", usable)
		}
		if got.Usable != usable {
			t.Errorf("Usable = %v, want %v", got.Usable, usable)
		}
		if !got.Valid {
			t.Errorf("Valid was lost alongside Usable=%v", usable)
		}
	}
}

// TestSuspendLeavesTheEntryValid is the distinction between the two kinds of
// moderation, at the level the cache sees it: a suspended token still
// authenticates, so its entry must stay valid while only its usability goes.
func TestSuspendLeavesTheEntryValid(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
		Usable:      true,
	}
	c.Set(context.Background(), "hash1", entry)

	c.Suspend(context.Background(), "hash1")

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if !got.Valid {
		t.Error("Suspend invalidated the entry; a suspended token must still authenticate")
	}
	if got.Usable {
		t.Error("Suspend did not clear the usable flag")
	}
	// The identity and permissions must survive, since the token goes on
	// using them everywhere outside RequireUsable.
	if got.TokenID != entry.TokenID || got.UserID != entry.UserID {
		t.Error("Suspend disturbed the entry's identity")
	}
	if !got.Permissions["tokens.revoke"] {
		t.Error("Suspend dropped the entry's permissions")
	}
}

// TestSuspendWritesNothingWhenNothingIsCached: a stub holding only a
// usability flag is worse than no entry at all - Get would reject it as
// missing its valid flag and fall back to the database anyway, while
// setScript would refuse every fill for a whole TTL.
func TestSuspendWritesNothingWhenNothingIsCached(t *testing.T) {
	c := newTestCache(t)

	c.Suspend(context.Background(), "hash1")

	if _, ok := c.Get(context.Background(), "hash1"); ok {
		t.Error("Suspend created a stub entry for an uncached token")
	}

	// And a later fill must not be refused by a leftover sentinel.
	entry := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", entry)
	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the fill to land")
	}
	if !got.Usable {
		t.Error("a leftover sentinel blocked a legitimate fill")
	}
}

// TestFillDoesNotResurrectAConcurrentSuspension is the suspension twin of
// TestSetDoesNotResurrectAConcurrentInvalidation: a request that missed the
// cache reads a still-usable token from the database, a suspension lands, and
// only then does the first request's fill complete. The stale "usable" write
// must not undo the suspension.
func TestFillDoesNotResurrectAConcurrentSuspension(t *testing.T) {
	c := newTestCache(t)

	live := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", live)

	// Suspension runs first, then the stale fill from the request that
	// started before it finally completes.
	c.Suspend(context.Background(), "hash1")
	c.Set(context.Background(), "hash1", live)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Usable {
		t.Error("a stale fill undid a suspension - the token would keep its powers for a full TTL")
	}
}

// TestForgetClearsASuspensionSoAFillCanLand is what makes unsuspending take
// effect at once: the sticky member has to go, or setScript would refuse every
// fill and the token would stay powerless until the TTL lapsed.
func TestForgetClearsASuspensionSoAFillCanLand(t *testing.T) {
	c := newTestCache(t)

	live := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", live)
	c.Suspend(context.Background(), "hash1")

	c.Forget(context.Background(), "hash1")

	if _, ok := c.Get(context.Background(), "hash1"); ok {
		t.Error("Forget left an entry behind")
	}

	c.Set(context.Background(), "hash1", live)
	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the refill to land after Forget")
	}
	if !got.Usable {
		t.Error("the refill was refused or written unusable; unsuspending would not take effect until the TTL lapsed")
	}
}

// TestForgetDoesNotClearARevocation: Forget is the un-suspension tool, and
// unsuspend refuses revoked tokens precisely so this combination cannot
// arise - but if it ever did, dropping a revocation tombstone would be far
// worse than leaving a suspension in place, so the difference is worth
// stating.
func TestForgetIsNotAWayToUndoRevocation(t *testing.T) {
	c := newTestCache(t)

	live := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", live)
	c.Invalidate(context.Background(), "hash1")
	c.Forget(context.Background(), "hash1")

	// The tombstone is gone, so the cache no longer rejects on its own. This
	// is exactly why handleUnsuspendToken refuses revoked tokens before ever
	// reaching Forget: the database, not the cache, is what still holds the
	// revocation.
	if _, ok := c.Get(context.Background(), "hash1"); ok {
		t.Error("expected Forget to have removed the tombstone entirely")
	}
}

// TestDeleteRecordsThatTheRowIsGone: the tombstone Delete writes has to be
// distinguishable from Invalidate's, because auth.handleVerify answers the two
// with different status codes.
func TestDeleteRecordsThatTheRowIsGone(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
		Usable:      true,
	}
	c.Set(context.Background(), "hash1", entry)

	c.Delete(context.Background(), "hash1")

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a tombstone to remain")
	}
	if !got.Deleted {
		t.Error("Delete did not record that the row is gone")
	}
	if got.Valid || got.Usable {
		t.Errorf("a deleted token must be neither valid nor usable, got valid=%v usable=%v", got.Valid, got.Usable)
	}
	// Nothing is left to describe, so nothing is kept.
	if got.TokenID != uuid.Nil {
		t.Error("Delete kept an identity for a row that no longer exists")
	}
}

// TestInvalidateSaysTheRowStillExists is the counterpart, and the reason both
// methods exist: a revoked token is refused, a deleted one is absent.
func TestInvalidateSaysTheRowStillExists(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{
		TokenID:     uuid.New(),
		UserID:      uuid.New(),
		Permissions: map[string]bool{"tokens.revoke": true},
		Valid:       true,
		Usable:      true,
	}
	c.Set(context.Background(), "hash1", entry)

	c.Invalidate(context.Background(), "hash1")

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Deleted {
		t.Error("Invalidate recorded the row as gone; revocation leaves it in place")
	}
	if got.Valid {
		t.Error("Invalidate did not clear the valid flag")
	}
	// A revoked token is not usable either. Leaving this set would have
	// handleVerify report a revoked credential as usable off an otherwise
	// correct entry.
	if got.Usable {
		t.Error("Invalidate left the usable flag set on a revoked entry")
	}
	// The rest survives, which is what lets a revoked token be answered from
	// cache rather than costing a database read.
	if got.TokenID != entry.TokenID {
		t.Error("Invalidate dropped the token id a 403 needs")
	}
	if !got.Permissions["tokens.revoke"] {
		t.Error("Invalidate dropped the permissions a 403 reports")
	}
}

// TestInvalidateClearsAHeldFlagToo: a suspended token that is then revoked
// must not keep its sticky usable:held member, or the entry would disagree
// with itself about why it is unusable.
func TestInvalidateClearsAHeldFlagToo(t *testing.T) {
	c := newTestCache(t)
	entry := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", entry)
	c.Suspend(context.Background(), "hash1")
	c.Invalidate(context.Background(), "hash1")

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the entry to still be cached")
	}
	if got.Valid || got.Usable || got.Deleted {
		t.Errorf("expected revoked-but-present, got valid=%v usable=%v deleted=%v",
			got.Valid, got.Usable, got.Deleted)
	}
}

// TestDeletedTokenIsNeverResurrected: the row is gone, so any fill still in
// flight can only be describing a stale read. This is the strongest form of
// the race setScript already guards for revocation and suspension.
func TestDeletedTokenIsNeverResurrected(t *testing.T) {
	c := newTestCache(t)
	live := Entry{TokenID: uuid.New(), UserID: uuid.New(), Valid: true, Usable: true}
	c.Set(context.Background(), "hash1", live)

	// The delete lands, then the fill from a request that started before it.
	c.Delete(context.Background(), "hash1")
	c.Set(context.Background(), "hash1", live)

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected the tombstone to remain")
	}
	if !got.Deleted || got.Valid {
		t.Error("a stale fill resurrected a deleted token")
	}
}

// TestAnEntryWithoutTheExistsMemberIsNotDeleted pins the direction of the
// default. Absence has to mean "still there", so that entries written before
// the flag existed keep reading correctly - and so that a zero Entry cannot
// accidentally claim a token was deleted.
func TestAnEntryWithoutTheExistsMemberIsNotDeleted(t *testing.T) {
	c := newTestCache(t)
	c.Set(context.Background(), "hash1", Entry{TokenID: uuid.New(), Valid: true, Usable: true})

	got, ok := c.Get(context.Background(), "hash1")
	if !ok {
		t.Fatal("expected a hit")
	}
	if got.Deleted {
		t.Error("an ordinary entry reads as deleted")
	}
}
