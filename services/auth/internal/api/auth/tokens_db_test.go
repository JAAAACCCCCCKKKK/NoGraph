package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	"github.com/google/uuid"
)

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding response: %v (%s)", err, rec.Body.String())
	}
	return body
}

// listTokens returns the caller's tokens as decoded rows.
func listTokens(t *testing.T, handler http.Handler, token string) []map[string]any {
	t.Helper()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/tokens", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from list, got %d (%s)", rec.Code, rec.Body.String())
	}

	raw, _ := decodeJSON(t, rec)["tokens"].([]any)
	rows := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		row, _ := entry.(map[string]any)
		rows = append(rows, row)
	}
	return rows
}

// TestThereIsNoCreateTokenRoute is the structural half of the design: a token
// may only come from the provider, so holding one must not mint another.
func TestThereIsNoCreateTokenRoute(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens", token, `{"name":"postman"}`))
	if rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Fatalf("POST /auth/tokens should not exist, got %d (%s)", rec.Code, rec.Body.String())
	}

	if count := len(listTokens(t, handler, token)); count != 1 {
		t.Fatalf("expected the token count to be unchanged at 1, got %d", count)
	}
}

// TestListAndDeleteRoundTrip covers the lifecycle a user actually controls.
func TestListAndDeleteRoundTrip(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)

	first := seedToken(t, s, user)
	second := seedToken(t, s, user)

	rows := listTokens(t, handler, first)
	if len(rows) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(rows))
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/tokens", first, ""))
	if body := rec.Body.String(); strings.Contains(body, first) || strings.Contains(body, second) {
		t.Error("list response leaks a token plaintext")
	}

	// Delete the second token using the first.
	var secondRow models.APIToken
	if err := db.Where("user_id = ?", user.ID).Order("created_at DESC").First(&secondRow).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+secondRow.ID.String(), first, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from delete, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The row is gone entirely, not merely revoked: this is what frees quota.
	var remaining int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", secondRow.ID).Count(&remaining).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if remaining != 0 {
		t.Error("delete left the row behind; it must be a hard delete to free quota")
	}

	// Deleting twice is a 404, not a second success.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+secondRow.ID.String(), first, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double delete, got %d", rec.Code)
	}
}

// TestQuotaBlocksMintingAtMaxTokens is the load-bearing rule: minting stops at
// max_tokens, and deleting a token frees the slot again.
func TestQuotaBlocksMintingAtMaxTokens(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 2)

	first := seedToken(t, s, user)
	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "second"}); err != nil {
		t.Fatalf("second token should be within quota: %v", err)
	}

	// The third exceeds it.
	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "third"}); !errors.Is(err, errQuotaExhausted) {
		t.Fatalf("expected errQuotaExhausted, got %v", err)
	}

	// Freeing a slot lets one more through.
	handler := newRouter(s)
	rows := listTokens(t, handler, first)
	victim, _ := rows[0]["id"].(string)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+victim, first, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from delete, got %d", rec.Code)
	}

	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "after delete"}); err != nil {
		t.Fatalf("deleting a token should have freed quota: %v", err)
	}
}

// TestRevokedTokensHoldQuotaPermanently is the moderation guarantee. A user
// whose tokens are revoked must not be able to delete the tombstones or mint a
// replacement — otherwise a ban lasts only as long as it takes to log in again.
func TestRevokedTokensHoldQuotaPermanently(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 1)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	var record models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&record).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	// A moderator revokes it.
	moderator := seedMinter(t, db, models.PermTokensRevoke)
	moderatorToken := seedToken(t, s, moderator, models.PermTokensRevoke)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+record.ID.String()+"/revoke", moderatorToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The token is dead.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still authenticates: %d", rec.Code)
	}

	// The tombstone still consumes the user's only quota slot.
	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "replacement"}); !errors.Is(err, errQuotaExhausted) {
		t.Fatalf("a revoked token must keep holding quota, got %v", err)
	}

	// And the owner cannot delete it to reclaim the slot. They would need a
	// live token to try, so grant the quota temporarily to prove the point.
	if err := db.Model(&models.User{}).Where("id = ?", user.ID).
		UpdateColumn("max_tokens", 2).Error; err != nil {
		t.Fatalf("raising quota: %v", err)
	}
	fresh := seedToken(t, s, user)

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+record.ID.String(), fresh, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("owner must not be able to delete a revoked token, got %d", rec.Code)
	}

	var stillThere int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", record.ID).Count(&stillThere).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if stillThere != 1 {
		t.Error("the revoked tombstone was removed")
	}
}

// TestRevokeRequiresPermission proves the moderation route is not reachable by
// an ordinary token, including against one's own tokens.
func TestRevokeRequiresPermission(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)

	var own models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&own).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+own.ID.String()+"/revoke", token, ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a token without tokens.revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Unauthenticated is a 401, not a 403: authentication is checked first.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(
		http.MethodPost, "/auth/tokens/"+own.ID.String()+"/revoke", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a token, got %d", rec.Code)
	}
}

// TestModeratorRevokesAcrossUsers is the counterpart: moderation deliberately
// reaches other people's tokens, unlike every other route here.
func TestModeratorRevokesAcrossUsers(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	target := seedUser(t, db, 5)
	targetToken := seedToken(t, s, target)
	moderator := seedMinter(t, db, models.PermTokensRevoke)
	moderatorToken := seedToken(t, s, moderator, models.PermTokensRevoke)

	var victim models.APIToken
	if err := db.Where("user_id = ?", target.ID).First(&victim).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+victim.ID.String()+"/revoke", moderatorToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", targetToken, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("target token should be dead, got %d", rec.Code)
	}

	// Revoking twice is a 404, not a silent second success.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+victim.ID.String()+"/revoke", moderatorToken, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double revoke, got %d", rec.Code)
	}
}

// TestTokensAreScopedToTheirOwner is the authorization test: one user must not
// see or delete another's tokens, and probing must not reveal existence.
func TestTokensAreScopedToTheirOwner(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	alice := seedUser(t, db, 5)
	bob := seedUser(t, db, 5)
	aliceToken := seedToken(t, s, alice)
	bobToken := seedToken(t, s, bob)

	if rows := listTokens(t, handler, aliceToken); len(rows) != 1 {
		t.Fatalf("expected alice to see exactly 1 token, got %d", len(rows))
	}

	// Find Bob's token ID directly, then have Alice try to delete it.
	var bobs models.APIToken
	if err := db.Where("user_id = ?", bob.ID).First(&bobs).Error; err != nil {
		t.Fatalf("loading bob's token: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+bobs.ID.String(), aliceToken, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when deleting another user's token, got %d", rec.Code)
	}

	// A nonexistent ID must be indistinguishable from someone else's.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, authedRequest(http.MethodDelete, "/auth/tokens/"+uuid.New().String(), aliceToken, ""))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown id, got %d", rec2.Code)
	}
	if rec.Body.String() != rec2.Body.String() {
		t.Errorf("responses differ, leaking existence:\n other user: %s\n unknown:    %s",
			rec.Body.String(), rec2.Body.String())
	}

	// Bob's token still works.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", bobToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("bob's token was affected by alice's request: %d", rec.Code)
	}
}

// TestMeReportsQuota is how a moderated user discovers why they are stuck.
func TestMeReportsQuota(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 3)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	body := decodeJSON(t, rec)
	if got, _ := body["max_tokens"].(float64); got != 3 {
		t.Errorf("expected max_tokens 3, got %v", body["max_tokens"])
	}
	if got, _ := body["tokens_used"].(float64); got != 1 {
		t.Errorf("expected tokens_used 1, got %v", body["tokens_used"])
	}
	if got, _ := body["token_permissions"].([]any); len(got) != 0 {
		t.Errorf("expected no token permissions, got %v", got)
	}
}

// TestEmptyPermissionsStillCarryGeneralPowers is the baseline your design
// rests on: a token with no permissions is not a crippled token. It can read
// its own account and manage its owner's tokens, and only those.
func TestEmptyPermissionsStillCarryGeneralPowers(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	for _, path := range []string{"/auth/me", "/auth/tokens"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, path, token, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("a permissionless token must still reach %s, got %d", path, rec.Code)
		}
	}

	// And deleting its own token is a general power too.
	rows := listTokens(t, handler, token)
	id, _ := rows[0]["id"].(string)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+id, token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("a permissionless token must be able to delete its own token, got %d", rec.Code)
	}
}

// TestPermissionsAreCappedByTheAccountCeiling is the anti-escalation rule. The
// request comes from a cookie the user controls, so the ceiling in
// user_permissions — which no request can write — has to be what decides.
func TestPermissionsAreCappedByTheAccountCeiling(t *testing.T) {
	s, db := dbServer(t)

	// The account may hold tokens.revoke but not tokens.immune.
	user := seedMinter(t, db, models.PermTokensRevoke)

	_, granted, err := s.issueToken(t.Context(), user.ID, issueIntent{
		Name:        "greedy",
		Permissions: []string{models.PermTokensRevoke, models.PermTokensImmune, "tokens.invented"},
	})
	if err != nil {
		t.Fatalf("issuing token: %v", err)
	}

	if len(granted) != 1 || granted[0] != models.PermTokensRevoke {
		t.Fatalf("expected only %s to be granted, got %v", models.PermTokensRevoke, granted)
	}
}

// TestPermissionsAreScopedToTheToken: two tokens of the same account can carry
// different powers, which is the reason permissions hang off tokens at all.
func TestPermissionsAreScopedToTheToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	powerful := seedToken(t, s, user, models.PermTokensRevoke)
	plain := seedToken(t, s, user)

	victim := seedUser(t, db, 5)
	seedToken(t, s, victim)
	var target models.APIToken
	if err := db.Where("user_id = ?", victim.ID).First(&target).Error; err != nil {
		t.Fatalf("loading target: %v", err)
	}

	// The plain token cannot revoke, even though its owner is entitled to.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+target.ID.String()+"/revoke", plain, ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a token without the permission must be refused, got %d", rec.Code)
	}

	// The powerful one can.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+target.ID.String()+"/revoke", powerful, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestImmuneTokenCannotBeRevokedExternally covers the protection permission,
// including that its holder can still delete it themselves.
func TestImmuneTokenCannotBeRevokedExternally(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	protectedUser := seedMinter(t, db, models.PermTokensImmune)
	protectedToken := seedToken(t, s, protectedUser, models.PermTokensImmune)

	var target models.APIToken
	if err := db.Where("user_id = ?", protectedUser.ID).First(&target).Error; err != nil {
		t.Fatalf("loading target: %v", err)
	}

	moderator := seedMinter(t, db, models.PermTokensRevoke)
	moderatorToken := seedToken(t, s, moderator, models.PermTokensRevoke)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+target.ID.String()+"/revoke", moderatorToken, ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 revoking an immune token, got %d (%s)", rec.Code, rec.Body.String())
	}

	// It still works.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", protectedToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("immune token should be untouched, got %d", rec.Code)
	}

	// Immunity is against *external* revocation. Its owner can still destroy it.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+target.ID.String(), protectedToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner must be able to delete their own immune token, got %d", rec.Code)
	}
}

// TestPermissionConstantsExist keeps the Go constants and the database catalog
// from drifting: a constant naming a row that was never seeded would fail
// closed at runtime, silently making a route unreachable.
func TestPermissionConstantsExist(t *testing.T) {
	_, db := dbServer(t)

	for _, name := range []string{
		models.PermTokensRevoke, models.PermTokensImmune,
		models.PermForumModerate, models.PermChatModerate,
	} {
		var count int64
		if err := db.Model(&models.Permission{}).Where("name = ?", name).Count(&count).Error; err != nil {
			t.Fatalf("counting %q: %v", name, err)
		}
		if count != 1 {
			t.Errorf("permission %q is not in the catalog; a migration must seed it", name)
		}
	}
}

func TestDeleteRejectsMalformedID(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/not-a-uuid", token, ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed id, got %d", rec.Code)
	}
}
