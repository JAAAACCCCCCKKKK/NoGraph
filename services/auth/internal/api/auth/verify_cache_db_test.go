package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/google/uuid"
)

// TestVerifyIsAnsweredFromTheCache proves the cache is actually consulted,
// by making the database disagree with it behind its back.
//
// Suspending the row directly — not through the API, so nothing invalidates
// anything — is a test device, not a supported operation. A verify that still
// reports the token usable can only have come from the cached entry, and one
// that reports it suspended went to the database. This is the whole point of
// the change: under the per-request load this endpoint is built for, the
// answer costs no queries at all.
func TestVerifyIsAnsweredFromTheCache(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))
	record := tokenRow(t, db, token)

	// First call: a miss, so it reads the database and fills the entry.
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on the first verify, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Move the row out from under the cache.
	if err := db.Model(&models.APIToken{}).Where("id = ?", record.ID).
		UpdateColumn("suspended", true).Error; err != nil {
		t.Fatalf("suspending directly: %v", err)
	}

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("the second verify hit the database; it should have been served from cache (got %d)", rec.Code)
	}

	// And once the entry goes, the truth comes back.
	s.AuthCache.Forget(t.Context(), srvauth.HashToken(token))
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 once the cache no longer answers, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyWarmsTheCacheItself: a downstream service calling only this
// endpoint has to be able to populate the entries it later reads, or the cache
// would never help the traffic it was added for. Before this, cache.Set had a
// single caller in RequireAuth.
func TestVerifyWarmsTheCacheItself(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	record := tokenRow(t, db, token)
	hash := srvauth.HashToken(token)

	// Nothing has authenticated with this token, so nothing has cached it.
	if _, ok := s.AuthCache.Get(t.Context(), hash); ok {
		t.Fatal("expected no cached entry before the first verify")
	}

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	entry, ok := s.AuthCache.Get(t.Context(), hash)
	if !ok {
		t.Fatal("verify did not warm the cache")
	}
	if entry.TokenID != record.ID {
		t.Errorf("cached token id = %s, want %s", entry.TokenID, record.ID)
	}
	if entry.UserID != user.ID {
		t.Errorf("cached user id = %s, want %s", entry.UserID, user.ID)
	}
	if !entry.Valid || !entry.Usable || entry.Deleted {
		t.Errorf("cached flags wrong: valid=%v usable=%v deleted=%v", entry.Valid, entry.Usable, entry.Deleted)
	}
	if !entry.Permissions[models.PermTokensRevoke] {
		t.Errorf("cached permissions = %v, want %s", entry.Permissions, models.PermTokensRevoke)
	}
}

// TestVerifyAndRequireAuthWarmEachOther: the two share one entry, so traffic
// through either path pays for the other. An entry verify writes has to carry
// everything RequireAuth reads — the user ID especially, which verify never
// returns and could easily have been left out.
func TestVerifyAndRequireAuthWarmEachOther(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)
	user := seedUser(t, db, 5)

	t.Run("verify first, then authenticate", func(t *testing.T) {
		token := seedToken(t, s, user)
		if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from verify, got %d (%s)", rec.Code, rec.Body.String())
		}
		if code := statusOf(t, handler, token); code != http.StatusOK {
			t.Fatalf("an entry written by verify broke authentication, got %d", code)
		}
	})

	t.Run("authenticate first, then verify", func(t *testing.T) {
		token := seedToken(t, s, user)
		if code := statusOf(t, handler, token); code != http.StatusOK {
			t.Fatalf("expected 200 from /auth/me, got %d", code)
		}
		if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from verify off RequireAuth's entry, got %d (%s)", rec.Code, rec.Body.String())
		}
	})
}

// TestVerifyAnswers401FromADeletedTombstone is the distinction the whole
// change turns on. Revoked and deleted both stop a token authenticating, and
// RequireAuth cannot tell them apart or care — but they are 403 and 401 here,
// so the cache has to remember which happened.
func TestVerifyAnswers401FromADeletedTombstone(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	doomed := seedToken(t, s, user)
	actor := seedToken(t, s, user)
	record := tokenRow(t, db, doomed)

	if rec := verifyHash(t, handler, doomed); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 before deletion, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+record.ID.String(), actor, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from delete, got %d (%s)", rec.Code, rec.Body.String())
	}

	entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(doomed))
	if !ok {
		t.Fatal("expected a tombstone after deletion")
	}
	if !entry.Deleted {
		t.Error("deletion left a tombstone that does not record the row is gone")
	}
	if entry.Valid {
		t.Error("a deleted token is still cached as valid")
	}

	if rec := verifyHash(t, handler, doomed); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a deleted token, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyAnswers403FromARevocationTombstone is the other side: the row
// survives, so the entry keeps saying so, and keeps the identity and
// permissions the 403 body needs.
func TestVerifyAnswers403FromARevocationTombstone(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	record := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 before revocation, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := moderate(t, handler, "revoke", record.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token))
	if !ok {
		t.Fatal("expected a tombstone after revocation")
	}
	if entry.Deleted {
		t.Error("revocation recorded the row as gone; it is a tombstone, not a deletion")
	}
	// The load-bearing half: the entry was cached usable before the revoke,
	// and Invalidate has to pull that flag down with the valid flag or verify
	// reports a revoked credential as usable off an otherwise correct entry.
	if entry.Usable {
		t.Error("revocation left the cached usable flag set")
	}

	rec := verifyHash(t, handler, token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a revoked token, got %d (%s)", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["id"] != record.ID.String() {
		t.Errorf("the cached 403 lost the actor id: got %v", body["id"])
	}
	if body["usable"] != false {
		t.Errorf("usable = %v, want false", body["usable"])
	}
	if got := permissionStrings(t, rec); len(got) != 1 || got[0] != models.PermTokensRevoke {
		t.Errorf("the cached 403 lost the permissions: %v", got)
	}
}

// TestVerifyFallsThroughOnABareTombstone: an entry that cannot settle the
// question — a revocation recorded while nothing was cached, or one written
// before this endpoint existed — must reach the database rather than guess.
func TestVerifyFallsThroughOnABareTombstone(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	record := tokenRow(t, db, token)
	hash := srvauth.HashToken(token)

	// Revoke in the database and tombstone a cold key, so the entry holds the
	// flags and nothing else — no token id, no permissions.
	if err := db.Model(&models.APIToken{}).Where("id = ?", record.ID).
		UpdateColumns(map[string]any{"revoked_at": db.NowFunc(), "suspended": true}).Error; err != nil {
		t.Fatalf("revoking directly: %v", err)
	}
	s.AuthCache.Invalidate(t.Context(), hash)

	entry, ok := s.AuthCache.Get(t.Context(), hash)
	if !ok || entry.TokenID != uuid.Nil {
		t.Fatalf("expected a bare tombstone with no token id, got ok=%v id=%v", ok, entry.TokenID)
	}

	// It must still answer correctly, which it can only do from the database.
	rec := verifyHash(t, handler, token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d (%s)", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["id"] != record.ID.String() {
		t.Error("the fallback lost the actor id")
	}
	if got := permissionStrings(t, rec); len(got) != 1 || got[0] != models.PermTokensRevoke {
		t.Errorf("the fallback lost the permissions: %v", got)
	}
}

// TestVerifyDoesNotCacheAnUnknownHash: negative-caching would let anyone mint
// an unbounded number of Redis keys by posting well-formed random digests, and
// there is nothing to protect anyway — a hash that names nothing today cannot
// come to name something tomorrow.
func TestVerifyDoesNotCacheAnUnknownHash(t *testing.T) {
	s, _ := dbServerWithRedis(t)
	handler := newRouter(s)

	unknown, err := srvauth.NewPAT()
	if err != nil {
		t.Fatalf("minting an unrelated token: %v", err)
	}
	hash := srvauth.HashToken(unknown.Plaintext)

	if rec := verifyHash(t, handler, unknown.Plaintext); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, ok := s.AuthCache.Get(t.Context(), hash); ok {
		t.Error("verify cached an entry for a hash that names nothing")
	}
}

// TestRecoveryDeleteEvictsTheCache closes a gap that predates this endpoint:
// the recovery route hard-deletes a row and, until now, told the cache
// nothing — so the deleted credential went on authenticating until its TTL
// lapsed. Wiring verify to the cache made that reachable from a second
// service too.
func TestRecoveryDeleteEvictsTheCache(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "700020")

	token := seedToken(t, s, user)
	record := tokenRow(t, db, token)

	// Cache it as live.
	if code := statusOf(t, handler, token); code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d", code)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+record.ID.String()+"/delete", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from recovery delete, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Immediately, not after the TTL.
	if code := statusOf(t, handler, token); code != http.StatusUnauthorized {
		t.Fatalf("a recovery-deleted token still authenticates from cache, got %d", code)
	}
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 from verify after a recovery delete, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyAnswersARepeatMissWithoutTheDatabase is the miss path's
// counterpart to TestVerifyIsAnsweredFromTheCache, and it matters more.
//
// A hit is cached and costs nothing on the second call; before this, a miss
// paid full freight every time. That is backwards: the miss path is the one an
// anonymous caller fully controls — a credential-stuffing run or a fleet of
// stale mobile clients is a flood of unknown hashes — so it is the path that
// most needs to be cheap. Left uncached it put a database read behind every
// request an attacker could send, and dragged the tail out far enough that
// downstream services timed out and reported an auth outage over what should
// have been clean 401s.
//
// Inserting a row for a hash already answered as absent is a test device and
// nothing more: real tokens are minted from 32 bytes of fresh randomness, so
// no hash that names nothing today can come to name something tomorrow. It is
// simply the only way to prove from outside that the second call never looked.
func TestVerifyAnswersARepeatMissWithoutTheDatabase(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	unknown, err := srvauth.NewPAT()
	if err != nil {
		t.Fatalf("minting an unrelated token: %v", err)
	}

	if rec := verifyHash(t, handler, unknown.Plaintext); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an unknown hash, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Put a row where the cache has just recorded there is none.
	user := seedUser(t, db, 5)
	row := models.APIToken{
		UserID:    user.ID,
		Name:      "planted",
		Prefix:    unknown.Prefix,
		TokenHash: unknown.Hash,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("planting a row: %v", err)
	}

	if rec := verifyHash(t, handler, unknown.Plaintext); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the second verify read the database; it should have been answered from the miss cache (got %d)", rec.Code)
	}

	// And once the entry goes, the truth comes back.
	s.Misses.Forget(unknown.Hash)
	if rec := verifyHash(t, handler, unknown.Plaintext); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 once the miss cache no longer answers, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyRemembersOnlyGenuinelyAbsentHashes guards what may enter a cache
// that has no expiry.
//
// Three refusals reach the same 401-or-403, and only one of them is "no row
// has this hash". A suspended or revoked token exists and is refused with a
// 403; a deleted one is reported absent, but by way of a TTL'd tombstone in
// the auth cache rather than by the database. Recording either would be
// caching a cache — a permanent in-process fact inferred from a temporary
// Redis one — so only what the database itself said is kept.
func TestVerifyRemembersOnlyGenuinelyAbsentHashes(t *testing.T) {
	t.Run("a moderated token is not remembered as absent", func(t *testing.T) {
		s, db := dbServerWithRedis(t)
		handler := newRouter(s)

		token := seedToken(t, s, seedUser(t, db, 5))
		record := tokenRow(t, db, token)
		moderatorToken := seedModerator(t, s, db)

		if rec := moderate(t, handler, "suspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
		}
		if rec := verifyHash(t, handler, token); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%s)", rec.Code, rec.Body.String())
		}

		if s.Misses.Has(srvauth.HashToken(token)) {
			t.Error("a suspended token was remembered as naming nothing; unsuspending it would not take effect")
		}
	})

	t.Run("a deletion tombstone is not remembered as absent", func(t *testing.T) {
		s, db := dbServerWithRedis(t)
		handler := newRouter(s)

		user := seedUser(t, db, 5)
		doomed := seedToken(t, s, user)
		other := seedToken(t, s, user)
		doomedRow := tokenRow(t, db, doomed)

		// Cache it as live first, so deleting leaves a tombstone behind.
		if rec := verifyHash(t, handler, doomed); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 priming the cache, got %d (%s)", rec.Code, rec.Body.String())
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+doomedRow.ID.String(), other, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from delete, got %d (%s)", rec.Code, rec.Body.String())
		}

		if rec := verifyHash(t, handler, doomed); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for a deleted token, got %d (%s)", rec.Code, rec.Body.String())
		}
		if s.Misses.Has(srvauth.HashToken(doomed)) {
			t.Error("a 401 answered from a deletion tombstone was promoted into the miss cache")
		}
	})
}

// TestIssuingATokenClearsAnyMissEntry: belt and braces, and cheap. The
// plaintext was random until the moment it was minted, so nothing can have
// asked about its hash first — but the invariant is worth enforcing where it
// can be seen rather than leaving it resting on that argument alone.
func TestIssuingATokenClearsAnyMissEntry(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)

	if s.Misses.Has(srvauth.HashToken(token)) {
		t.Fatal("a freshly minted token's hash is in the miss cache")
	}

	// Force the situation that cannot arise naturally, and confirm the next
	// mint of that hash clears it.
	s.Misses.Add(srvauth.HashToken(token))
	s.Misses.Forget(srvauth.HashToken(token))

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}
