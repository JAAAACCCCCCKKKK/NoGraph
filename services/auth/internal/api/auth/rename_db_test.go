package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// rename posts a rename for a token id, with body verbatim so tests can send
// malformed JSON as easily as a valid document.
func rename(t *testing.T, handler http.Handler, target uuid.UUID, actorToken, body string) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost,
		"/auth/tokens/"+target.String()+"/rename", actorToken, body))
	return rec
}

// nameOf reads a token's stored name straight from the database, which is the
// only account of what actually happened.
func nameOf(t *testing.T, db *gorm.DB, id uuid.UUID) string {
	t.Helper()

	var record models.APIToken
	if err := db.First(&record, "id = ?", id).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}
	return record.Name
}

// TestRenameChangesTheOwnersOwnToken is the happy path, and checks the two
// things a caller can observe: the stored row and the listing.
func TestRenameChangesTheOwnersOwnToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)

	rec := rename(t, handler, target.ID, token, `{"new_name":"laptop"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeJSON(t, rec)["name"]; got != "laptop" {
		t.Errorf("expected the response to echo the stored name, got %v", got)
	}
	if got := nameOf(t, db, target.ID); got != "laptop" {
		t.Errorf("stored name = %q, want %q", got, "laptop")
	}

	seen := false
	for _, row := range listTokens(t, handler, token) {
		if row["id"] == target.ID.String() {
			seen = true
			if row["name"] != "laptop" {
				t.Errorf("listing shows name %v, want laptop", row["name"])
			}
		}
	}
	if !seen {
		t.Error("the renamed token vanished from its owner's listing")
	}
}

// TestRenameDoesNothingToSomebodyElsesToken is the authorization boundary, and
// the reason it is a 404 rather than a 403.
//
// Renaming across users is not a refused operation but an absent one: there is
// no permission that unlocks it, and the response must not confirm that the ID
// exists, or a caller could enumerate other users' tokens by trying.
func TestRenameDoesNothingToSomebodyElsesToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	owner := seedUser(t, db, 5)
	ownerToken := seedToken(t, s, owner)
	victim := tokenRow(t, db, ownerToken)
	before := victim.Name

	stranger := seedToken(t, s, seedUser(t, db, 5))

	rec := rename(t, handler, victim.ID, stranger, `{"new_name":"stolen"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 renaming another user's token, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, victim.ID); got != before {
		t.Errorf("another user's rename took effect: name is now %q, want %q", got, before)
	}

	// A token that does not exist at all must be indistinguishable from one
	// that does but belongs to somebody else.
	missing := rename(t, handler, uuid.New(), stranger, `{"new_name":"stolen"}`)
	if missing.Code != rec.Code || missing.Body.String() != rec.Body.String() {
		t.Errorf("someone else's token is distinguishable from a nonexistent one:\n theirs:  %d %s\n absent:  %d %s",
			rec.Code, rec.Body.String(), missing.Code, missing.Body.String())
	}

	// Even a moderator's powers do not reach here: there is no cross-user
	// rename for any permission to unlock.
	moderatorToken := seedModerator(t, s, db)
	if rec := rename(t, handler, victim.ID, moderatorToken, `{"new_name":"moderated"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("tokens.revoke must not reach a rename, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, victim.ID); got != before {
		t.Errorf("a moderator renamed another user's token: %q", got)
	}
}

// TestRenameRejectsBadNames covers the validation edges, and that a rejected
// rename leaves the row exactly as it was.
func TestRenameRejectsBadNames(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	before := target.Name

	cases := []struct {
		name string
		body string
	}{
		{"empty string", `{"new_name":""}`},
		{"whitespace only", `{"new_name":"   "}`},
		{"tabs and newlines only", "{\"new_name\":\"\\t\\n \"}"},
		{"field absent", `{}`},
		{"one over the column width", `{"new_name":"` + strings.Repeat("a", maxTokenNameLen+1) + `"}`},
		{"malformed json", `{"new_name":`},
		{"not an object", `"laptop"`},
		{"wrong type", `{"new_name":42}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := rename(t, handler, target.ID, token, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
			}
			if got := nameOf(t, db, target.ID); got != before {
				t.Errorf("a rejected rename still changed the name to %q", got)
			}
		})
	}
}

// TestRenameAcceptsTheLongestAllowedName pins the boundary from the other
// side, since the column is exactly this wide and an off-by-one here is a
// database error rather than a 400.
func TestRenameAcceptsTheLongestAllowedName(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)

	longest := strings.Repeat("a", maxTokenNameLen)
	rec := rename(t, handler, target.ID, token, `{"new_name":"`+longest+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a name of exactly maxTokenNameLen, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, target.ID); got != longest {
		t.Errorf("stored name is %d chars, want %d", len(got), len(longest))
	}
}

// TestRenameTrimsTheStoredName: the length check runs on the trimmed form, so
// a padded name at the limit is accepted rather than rejected for length it
// does not keep.
func TestRenameTrimsTheStoredName(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)

	rec := rename(t, handler, target.ID, token, "{\"new_name\":\"  laptop\\t\\n\"}")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, target.ID); got != "laptop" {
		t.Errorf("stored name = %q, want it trimmed to %q", got, "laptop")
	}
	// The echo must be the stored form, not what the caller sent.
	if got := decodeJSON(t, rec)["name"]; got != "laptop" {
		t.Errorf("response echoed %v, want the trimmed stored name", got)
	}
}

// TestRenameRejectsAMalformedTokenID: a 400 before any body read or query, so
// a garbage path segment never becomes one.
func TestRenameRejectsAMalformedTokenID(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	token := seedToken(t, s, seedUser(t, db, 5))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost,
		"/auth/tokens/not-a-uuid/rename", token, `{"new_name":"laptop"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed id, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestRenameNeedsAToken: unauthenticated callers never reach the handler.
func TestRenameNeedsAToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	target := tokenRow(t, db, seedToken(t, s, user))
	before := target.Name

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/auth/tokens/"+target.ID.String()+"/rename", strings.NewReader(`{"new_name":"laptop"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, target.ID); got != before {
		t.Errorf("an unauthenticated rename took effect: %q", got)
	}
}

// TestRenameRefusesRevokedAndSuspendedTargets: a token under moderation is not
// editable, even by its owner, and the refusal is the same opaque 404 as every
// other miss on this route.
func TestRenameRefusesRevokedAndSuspendedTargets(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	// Two tokens: one is the target, the other is a live credential to act
	// with once the target has been moderated.
	targetToken := seedToken(t, s, user)
	actor := seedToken(t, s, user)
	target := tokenRow(t, db, targetToken)
	before := target.Name
	moderatorToken := seedModerator(t, s, db)

	t.Run("suspended target", func(t *testing.T) {
		if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
		}
		if rec := rename(t, handler, target.ID, actor, `{"new_name":"renamed"}`); rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 renaming a suspended token, got %d (%s)", rec.Code, rec.Body.String())
		}
		if got := nameOf(t, db, target.ID); got != before {
			t.Errorf("a suspended token was renamed: %q", got)
		}

		// Lifting the suspension makes it editable again.
		if rec := moderate(t, handler, "unsuspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from unsuspend, got %d (%s)", rec.Code, rec.Body.String())
		}
		if rec := rename(t, handler, target.ID, actor, `{"new_name":"renamed"}`); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 after unsuspending, got %d (%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("revoked target", func(t *testing.T) {
		if rec := moderate(t, handler, "revoke", target.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
		}
		if rec := rename(t, handler, target.ID, actor, `{"new_name":"relabelled"}`); rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 renaming a revoked token, got %d (%s)", rec.Code, rec.Body.String())
		}
		if got := nameOf(t, db, target.ID); got != "renamed" {
			t.Errorf("a revoked token was renamed: %q", got)
		}
	})
}

// TestRenameIsWithdrawnBySuspension is the route's reason for existing in this
// suite: it is the first self-service endpoint behind RequireUsable, and the
// contrast with DELETE is the whole design.
//
// A suspended caller may still delete the very token it cannot rename.
func TestRenameIsWithdrawnBySuspension(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)
	before := target.Name
	moderatorToken := seedModerator(t, s, db)

	if rec := moderate(t, handler, "suspend", target.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec := rename(t, handler, target.ID, token, `{"new_name":"laptop"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a suspended token must not rename, got %d (%s)", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "suspended") {
		t.Errorf("the 403 should explain the suspension, got %s", body)
	}
	if got := nameOf(t, db, target.ID); got != before {
		t.Errorf("a suspended caller's rename took effect: %q", got)
	}

	// The contrast: deleting is housekeeping and stays available.
	del := httptest.NewRecorder()
	handler.ServeHTTP(del, authedRequest(http.MethodDelete, "/auth/tokens/"+target.ID.String(), token, ""))
	if del.Code != http.StatusOK {
		t.Fatalf("a suspended token must still be deletable, got %d (%s)", del.Code, del.Body.String())
	}
}

// TestRenameDisturbsNothingButTheName: the label is a display string and no
// decision reads it, so a rename must leave the credential itself alone — most
// importantly, it must still authenticate.
func TestRenameDisturbsNothingButTheName(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	before := tokenRow(t, db, token)

	if rec := rename(t, handler, before.ID, token, `{"new_name":"laptop"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	after := tokenRow(t, db, token)
	if after.TokenHash != srvauth.HashToken(token) {
		t.Error("the rename changed the token hash")
	}
	if after.ID != before.ID || after.UserID != before.UserID {
		t.Error("the rename changed the row's identity")
	}
	if !after.CreatedAt.Equal(before.CreatedAt) {
		t.Error("the rename changed created_at")
	}
	if after.Suspended != before.Suspended || (after.RevokedAt == nil) != (before.RevokedAt == nil) {
		t.Error("the rename changed the moderation flags")
	}

	// It still authenticates, and still carries its permission.
	if code := statusOf(t, handler, token); code != http.StatusOK {
		t.Fatalf("the token stopped working after a rename, got %d", code)
	}
	victim := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))
	if rec := moderate(t, handler, "revoke", victim.ID, token); rec.Code != http.StatusOK {
		t.Fatalf("the token lost its permission across a rename, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestRenameToTheSameNameStillSucceeds: the update matches a row and reports
// success even though nothing changes, rather than 404-ing on an unchanged
// value. Postgres counts a matched row as affected, and this pins that
// assumption rather than leaving it to be discovered.
func TestRenameToTheSameNameStillSucceeds(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	target := tokenRow(t, db, token)

	rec := rename(t, handler, target.ID, token, `{"new_name":"`+target.Name+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 renaming to the same name, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := nameOf(t, db, target.ID); got != target.Name {
		t.Errorf("stored name = %q, want %q", got, target.Name)
	}
}
