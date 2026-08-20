package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// tokenRow loads the stored row for a plaintext token, which is the only way
// a test can learn a token's ID: nothing ever returns it alongside the secret.
func tokenRow(t *testing.T, db *gorm.DB, plaintext string) models.APIToken {
	t.Helper()

	var record models.APIToken
	if err := db.Where("token_hash = ?", srvauth.HashToken(plaintext)).First(&record).Error; err != nil {
		t.Fatalf("loading token row: %v", err)
	}
	return record
}

// seedModerator returns a token carrying tokens.revoke, which is what the
// suspend, unsuspend and revoke routes all demand.
func seedModerator(t *testing.T, s *Handler, db *gorm.DB) string {
	t.Helper()

	user := seedMinter(t, db, models.PermTokensRevoke)
	return seedToken(t, s, user, models.PermTokensRevoke)
}

// moderate performs one moderation action ("suspend", "unsuspend", "revoke")
// against a token id.
//
// Each call spends one unit of the moderation rate limit's burst, which is
// per-moderator: a test needing many actions should either stay well under
// the burst or seed a second moderator.
func moderate(t *testing.T, handler http.Handler, action string, target uuid.UUID, actorToken string) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost,
		"/auth/tokens/"+target.String()+"/"+action, actorToken, ""))
	return rec
}

// statusOf reports what a token gets from an ordinary authenticated route,
// one that sits outside RequireUsable.
func statusOf(t *testing.T, handler http.Handler, token string) int {
	t.Helper()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	return rec.Code
}

// TestSuspensionWithdrawsPowersButNotAuthentication is the shape of the whole
// feature, and the distinction it turns on.
//
// A suspended token is not a dead token. It still authenticates, still reads
// its own account, still lists and deletes its owner's tokens — everything a
// user needs to see their situation and tidy up. What it loses is the routes
// behind RequireUsable, with a 403 that says so rather than an opaque 401.
func TestSuspensionWithdrawsPowersButNotAuthentication(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	moderatorToken := seedModerator(t, s, db)
	subject := tokenRow(t, db, moderatorToken)
	victim := seedToken(t, s, seedUser(t, db, 5))
	victimRow := tokenRow(t, db, victim)

	// A second moderator does the suspending, since a suspended token cannot
	// lift its own suspension.
	otherModerator := seedModerator(t, s, db)
	if rec := moderate(t, handler, "suspend", subject.ID, otherModerator); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Still authenticates.
	if code := statusOf(t, handler, moderatorToken); code != http.StatusOK {
		t.Fatalf("a suspended token must still authenticate, got %d", code)
	}

	// Still lists.
	if rows := listTokens(t, handler, moderatorToken); len(rows) == 0 {
		t.Error("a suspended token must still list its owner's tokens")
	}

	// But its reach is gone, with an explanatory 403 rather than a 401.
	rec := moderate(t, handler, "revoke", victimRow.ID, moderatorToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a suspended token must not moderate, got %d (%s)", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "suspended") {
		t.Errorf("the 403 should explain the suspension, got %s", body)
	}

	// The victim is untouched, so the refusal happened before the handler.
	if reloaded := tokenRow(t, db, victim); reloaded.RevokedAt != nil {
		t.Error("a suspended moderator's revoke still took effect")
	}
}

// TestUnsuspendRestoresPowersImmediately is the other half, and the one with a
// trap in it.
//
// Suspension leaves a sticky usable:false member that Set deliberately refuses
// to overwrite, so an unsuspend that did anything short of dropping the cache
// entry would leave the token powerless for a further TTL — and would look
// correct in any test patient enough to wait.
func TestUnsuspendRestoresPowersImmediately(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	moderatorToken := seedModerator(t, s, db)
	subject := tokenRow(t, db, moderatorToken)
	victim := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))
	otherModerator := seedModerator(t, s, db)

	// Prime the cache, so the suspension below has something to fight.
	if code := statusOf(t, handler, moderatorToken); code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d", code)
	}

	if rec := moderate(t, handler, "suspend", subject.ID, otherModerator); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	// The suspension has to bite on the very next request, cached or not.
	if rec := moderate(t, handler, "revoke", victim.ID, moderatorToken); rec.Code != http.StatusForbidden {
		t.Fatalf("expected the cached token to lose its powers at once, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := moderate(t, handler, "unsuspend", subject.ID, otherModerator); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from unsuspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	// No TTL wait: this fails if unsuspend leaves the sticky member behind.
	if rec := moderate(t, handler, "revoke", victim.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("an unsuspended token must regain its powers immediately, got %d (%s)", rec.Code, rec.Body.String())
	}

	if reloaded := tokenRow(t, db, moderatorToken); reloaded.Suspended {
		t.Error("unsuspend returned 200 but left suspended = true in the database")
	}
}

// TestSuspensionIsCachedAsUnusableNotInvalid pins the mechanism the tests
// above observe only through their effects.
//
// The cached entry has to stay *valid* — the token still authenticates — while
// its usability flips. Reusing Invalidate here would be the easy mistake and
// would turn every suspension into a 401.
func TestSuspensionIsCachedAsUnusableNotInvalid(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if code := statusOf(t, handler, token); code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d", code)
	}
	entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token))
	if !ok {
		t.Fatal("expected the token to be cached")
	}
	if !entry.Valid || !entry.Usable {
		t.Fatalf("a live token should cache as valid and usable, got valid=%v usable=%v", entry.Valid, entry.Usable)
	}

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	entry, ok = s.AuthCache.Get(t.Context(), srvauth.HashToken(token))
	if !ok {
		t.Fatal("expected an entry to still be cached after suspend")
	}
	if !entry.Valid {
		t.Error("suspend invalidated the entry; a suspended token must still authenticate")
	}
	if entry.Usable {
		t.Error("suspend did not clear the cached usable flag")
	}

	if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from unsuspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	if entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token)); ok && !entry.Usable {
		t.Error("unsuspend left the sticky usable:false member in place")
	}
}

// TestUsableFlagSurvivesARoundTripThroughTheCache is the regression guard for
// a flag that is set on write and dropped on read: nothing else in the suite
// notices, because the second request simply re-derives the right answer from
// a miss. Here the entry is written and read back directly.
func TestUsableFlagSurvivesARoundTripThroughTheCache(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	hash := srvauth.HashToken(token)

	if code := statusOf(t, handler, token); code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d", code)
	}

	entry, ok := s.AuthCache.Get(t.Context(), hash)
	if !ok {
		t.Fatal("expected a cached entry")
	}
	if !entry.Usable {
		t.Fatal("Usable came back false for a live token: the flag is written but not read back")
	}

	// And explicitly, in both directions, with no HTTP in the way.
	s.AuthCache.Set(t.Context(), hash, entry)
	if reread, ok := s.AuthCache.Get(t.Context(), hash); !ok || !reread.Usable {
		t.Errorf("Usable=true did not survive a Set/Get round trip (ok=%v)", ok)
	}
}

// TestRevokedTokenIsRejectedOutrightNotMerelyUnusable keeps the two levels of
// moderation distinct. Revocation is still a 401 at the door; only suspension
// is the softer, explain-yourself 403.
func TestRevokedTokenIsRejectedOutrightNotMerelyUnusable(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "revoke", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	if code := statusOf(t, handler, token); code != http.StatusUnauthorized {
		t.Fatalf("a revoked token must not authenticate at all, got %d", code)
	}
}

// TestRevokeAlsoSuspends covers the coupling between the two flags, and the
// 200 is load-bearing: writing the two columns as two chained UpdateColumn
// calls issues two UPDATEs, and the second matches nothing because the first
// has already falsified its revoked_at IS NULL condition — reporting a
// successful revocation as a 404.
func TestRevokeAlsoSuspends(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "revoke", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	reloaded := tokenRow(t, db, token)
	if reloaded.RevokedAt == nil {
		t.Error("revoke did not set revoked_at")
	}
	if !reloaded.Suspended {
		t.Error("revoke did not set suspended; the two columns must be written in one statement")
	}
}

// TestRevocationIsNotUndoableThroughUnsuspend is the ban-integrity edge case.
//
// Revoking sets suspended as well, which leaves an unsuspend route staring at
// a suspended row it would otherwise happily clear — answering "Token
// unsuspended" for a credential that stays permanently dead, and quietly
// undoing half a moderator's decision.
func TestRevocationIsNotUndoableThroughUnsuspend(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "revoke", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unsuspend must not reach a revoked token, got %d (%s)", rec.Code, rec.Body.String())
	}

	reloaded := tokenRow(t, db, token)
	if reloaded.RevokedAt == nil {
		t.Error("the revocation was cleared")
	}
	if !reloaded.Suspended {
		t.Error("unsuspend cleared a revoked token's suspension flag")
	}
	if code := statusOf(t, handler, token); code != http.StatusUnauthorized {
		t.Fatalf("a revoked token must stay rejected, got %d", code)
	}
}

// TestSuspendRefusesARevokedToken is the other direction: revocation has
// already done everything suspension could, so there is nothing to do and the
// route must not report otherwise.
func TestSuspendRefusesARevokedToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "revoke", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 suspending a revoked token, got %d (%s)", rec.Code, rec.Body.String())
	}

	// A revoked-but-not-suspended row is the case the revoked_at guard
	// actually earns its place on: revoking through the API sets both columns,
	// so "suspended = FALSE" alone would already refuse. Rows revoked before
	// migration 000007, or straight in the database, have only revoked_at —
	// and must be refused just the same rather than being quietly reopened as
	// suspendable.
	legacy := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))
	if err := db.Model(&models.APIToken{}).Where("id = ?", legacy.ID).
		UpdateColumns(map[string]any{"revoked_at": time.Now().UTC(), "suspended": false}).Error; err != nil {
		t.Fatalf("revoking directly: %v", err)
	}

	if rec := moderate(t, handler, "suspend", legacy.ID, moderatorToken); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 suspending a legacy revoked row, got %d (%s)", rec.Code, rec.Body.String())
	}
	var stillUnsuspended models.APIToken
	if err := db.First(&stillUnsuspended, "id = ?", legacy.ID).Error; err != nil {
		t.Fatalf("reloading: %v", err)
	}
	if stillUnsuspended.Suspended {
		t.Error("a revoked row was suspended through the API")
	}
}

// TestSuspendAndUnsuspendAreNotIdempotent: repeating either is a 404 rather
// than a second success, matching revoke. A moderator acting on a stale view
// should learn that someone got there first.
func TestSuspendAndUnsuspendAreNotIdempotent(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	// Unsuspending a token that was never suspended is a 404, not a no-op 200.
	if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 unsuspending a live token, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from the first suspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from the first unsuspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double unsuspend, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestSuspensionRoutesRequirePermission: suspension reaches other people's
// tokens exactly as revocation does, so it must be gated exactly as tightly.
// An ordinary token may not use it even against its own token.
func TestSuspensionRoutesRequirePermission(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	own := tokenRow(t, db, token)

	for _, action := range []string{"suspend", "unsuspend"} {
		rec := moderate(t, handler, action, own.ID, token)
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403 for %s without %s, got %d (%s)",
				action, models.PermTokensRevoke, rec.Code, rec.Body.String())
		}
	}

	// Unauthenticated is a 401, and the route must not be reachable at all.
	for _, action := range []string{"suspend", "unsuspend"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
			"/auth/tokens/"+own.ID.String()+"/"+action, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 for unauthenticated %s, got %d", action, rec.Code)
		}
	}

	if reloaded := tokenRow(t, db, token); reloaded.Suspended {
		t.Error("a refused suspend still changed the row")
	}
}

// TestImmuneTokenCannotBeSuspended: immunity has to cover suspension too, or
// it protects nothing — a moderator refused a revoke could simply suspend the
// token instead and strip it of everything that made it worth protecting.
//
// Unsuspension is deliberately not covered by immunity, and the second half
// checks that: the permission protects a token from being taken away, and
// giving one back is not that.
func TestImmuneTokenCannotBeSuspended(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	protectedUser := seedMinter(t, db, models.PermTokensImmune)
	protectedToken := seedToken(t, s, protectedUser, models.PermTokensImmune)
	target := tokenRow(t, db, protectedToken)
	moderatorToken := seedModerator(t, s, db)

	rec := moderate(t, handler, "suspend", target.ID, moderatorToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 suspending an immune token, got %d (%s)", rec.Code, rec.Body.String())
	}
	if reloaded := tokenRow(t, db, protectedToken); reloaded.Suspended {
		t.Fatal("the immune token was suspended anyway")
	}

	// Suspend it out of band — the API refuses, which is the point — so that
	// unsuspend has something to act on.
	if err := db.Model(&models.APIToken{}).Where("id = ?", target.ID).
		UpdateColumn("suspended", true).Error; err != nil {
		t.Fatalf("suspending directly: %v", err)
	}

	if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("immunity must not block unsuspension, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestSuspendedTokenCanStillBeDeletedByItsOwner is the deliberate limit of
// suspension, and worth a test precisely because it looks like a hole.
//
// Deleting frees the quota slot, so a suspended user can mint a replacement
// and carry on. That is intended: suspension withdraws what a token may do,
// not a user's ability to manage their own account, and revocation is the tool
// for a hold that cannot be shrugged off. DELETE is therefore mounted outside
// RequireUsable — if that ever changes by accident, this test says so.
func TestSuspendedTokenCanStillBeDeletedByItsOwner(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The suspended token deletes itself, which also proves it authenticated.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+target.ID.String(), token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("a suspended token must still be deletable by its owner, got %d (%s)", rec.Code, rec.Body.String())
	}

	var remaining int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", target.ID).Count(&remaining).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if remaining != 0 {
		t.Error("the delete reported success but left the row behind")
	}
}

// TestRecoveryCanDeleteSuspendedTokens: the recovery route matches the owner's
// own DELETE, for the same reason. Only revoked rows are out of reach there.
func TestRecoveryCanDeleteSuspendedTokens(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "700010")

	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+target.ID.String()+"/delete", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery should delete a suspended token, got %d (%s)", rec.Code, rec.Body.String())
	}

	var remaining int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", target.ID).Count(&remaining).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if remaining != 0 {
		t.Error("the row survived a successful recovery delete")
	}
}

// TestSuspendedTokenStillHoldsItsQuotaSlot: the row survives a suspension, so
// the slot stays spent for as long as the owner leaves it there.
func TestSuspendedTokenStillHoldsItsQuotaSlot(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 1)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "replacement"}); err == nil {
		t.Fatal("a suspended token keeps holding quota while it exists; minting should have failed")
	}
}

// TestSuspensionIsVisibleInTheTokenList: the owner's list is where they find
// out, and it is reachable while suspended precisely so they can. Being held
// with no visible reason is the failure mode worth avoiding.
func TestSuspensionIsVisibleInTheTokenList(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	for _, row := range listTokens(t, handler, token) {
		if row["id"] == target.ID.String() && row["suspended"] != false {
			t.Fatalf("expected suspended = false before suspension, got %v", row["suspended"])
		}
	}

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Listed by the suspended token itself: the route is outside RequireUsable
	// so that a held user can still see why.
	seen := false
	for _, row := range listTokens(t, handler, token) {
		if row["id"] != target.ID.String() {
			continue
		}
		seen = true
		if row["suspended"] != true {
			t.Errorf("expected suspended = true in the listing, got %v", row["suspended"])
		}
	}
	if !seen {
		t.Error("a suspended token vanished from its owner's listing")
	}
}

// TestSuspensionRoutesRejectAMalformedTokenID: a 400 before any database work,
// so a garbage path segment never becomes a query.
func TestSuspensionRoutesRejectAMalformedTokenID(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	moderatorToken := seedModerator(t, s, db)

	for _, action := range []string{"suspend", "unsuspend"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodPost,
			"/auth/tokens/not-a-uuid/"+action, moderatorToken, ""))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for %s with a malformed id, got %d (%s)",
				action, rec.Code, rec.Body.String())
		}
	}

	// A well-formed id for a token that does not exist is a 404, and must not
	// be distinguishable from one belonging to somebody else.
	for _, action := range []string{"suspend", "unsuspend"} {
		rec := moderate(t, handler, action, uuid.New(), moderatorToken)
		if rec.Code != http.StatusNotFound {
			t.Errorf("expected 404 for %s of an unknown token, got %d (%s)",
				action, rec.Code, rec.Body.String())
		}
	}
}

// TestModerationBurstClearsAWholeBanSweep guards the rate limit's burst
// against being tightened back to something that looks prudent and is not.
//
// Banning a user means revoking every token they hold, up to max_tokens, in
// one go. The moderation budget is keyed per moderator, so a burst below that
// makes the documented procedure impossible to carry out without sleeping
// between calls — and a half-finished ban leaves the target with a working
// credential.
func TestModerationBurstClearsAWholeBanSweep(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	const quota = 5
	user := seedUser(t, db, quota)
	targets := make([]uuid.UUID, 0, quota)
	for i := 0; i < quota; i++ {
		targets = append(targets, tokenRow(t, db, seedToken(t, s, user)).ID)
	}

	moderatorToken := seedModerator(t, s, db)
	for i, target := range targets {
		if rec := moderate(t, handler, "revoke", target, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("ban sweep stalled at token %d of %d: got %d (%s)",
				i+1, quota, rec.Code, rec.Body.String())
		}
	}
}
