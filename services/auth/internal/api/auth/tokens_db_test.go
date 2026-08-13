package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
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

func TestCreateListRevokeRoundTrip(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "tokens@example.com")
	handler := newRouter(s)
	bootstrap := seedToken(t, s, user)

	// Create.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens", bootstrap,
		`{"name":"postman","expires_in_seconds":3600}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d (%s)", rec.Code, rec.Body.String())
	}

	created := decodeJSON(t, rec)
	minted, _ := created["token"].(string)
	if minted == "" {
		t.Fatal("expected a token in the create response")
	}

	// The freshly minted token must authenticate.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", minted, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("minted token did not authenticate: %d", rec.Code)
	}

	// List: two tokens, and no secrets anywhere in the payload.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/tokens", bootstrap, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from list, got %d", rec.Code)
	}
	if body := rec.Body.String(); contains(body, minted) || contains(body, bootstrap) {
		t.Error("list response leaks a token plaintext")
	}

	listed := decodeJSON(t, rec)
	tokens, _ := listed["tokens"].([]any)
	if len(tokens) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(tokens))
	}

	// Revoke the minted one.
	var mintedID string
	for _, entry := range tokens {
		row, _ := entry.(map[string]any)
		if row["name"] == "postman" {
			mintedID, _ = row["id"].(string)
		}
	}
	if mintedID == "" {
		t.Fatal("could not find the created token in the list")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+mintedID, bootstrap, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	// It must stop authenticating immediately.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", minted, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still authenticates: %d", rec.Code)
	}

	// Revoking twice is a 404, not a second success.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+mintedID, bootstrap, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double revoke, got %d", rec.Code)
	}
}

// TestTokensAreScopedToTheirOwner is the authorization test: one user must not
// see or revoke another's tokens, and probing must not reveal existence.
func TestTokensAreScopedToTheirOwner(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	alice := seedUser(t, db, "alice@example.com")
	bob := seedUser(t, db, "bob@example.com")
	aliceToken := seedToken(t, s, alice)
	bobToken := seedToken(t, s, bob)

	// Alice sees only her own token.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/tokens", aliceToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	tokens, _ := decodeJSON(t, rec)["tokens"].([]any)
	if len(tokens) != 1 {
		t.Fatalf("expected alice to see exactly 1 token, got %d", len(tokens))
	}

	// Find Bob's token ID directly, then have Alice try to revoke it.
	var bobs models.APIToken
	if err := db.Where("user_id = ?", bob.ID).First(&bobs).Error; err != nil {
		t.Fatalf("loading bob's token: %v", err)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+bobs.ID.String(), aliceToken, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when revoking another user's token, got %d", rec.Code)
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

func TestCreateTokenValidation(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "validate@example.com")
	handler := newRouter(s)
	token := seedToken(t, s, user)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"empty body defaults", ``, http.StatusCreated},
		{"empty object defaults", `{}`, http.StatusCreated},
		{"named", `{"name":"laptop"}`, http.StatusCreated},
		{"zero expiry rejected", `{"expires_in_seconds":0}`, http.StatusBadRequest},
		{"negative expiry rejected", `{"expires_in_seconds":-1}`, http.StatusBadRequest},
		{"over-long expiry rejected", `{"expires_in_seconds":31536001}`, http.StatusBadRequest},
		{"max expiry accepted", `{"expires_in_seconds":31536000}`, http.StatusCreated},
		{"malformed json", `{"name":`, http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens", token, tc.body))
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d (%s)", tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRevokeRejectsMalformedID(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "malformed@example.com")
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/not-a-uuid", token, ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed id, got %d", rec.Code)
	}
}

func contains(haystack, needle string) bool {
	return needle != "" && len(haystack) >= len(needle) &&
		func() bool {
			for i := 0; i+len(needle) <= len(haystack); i++ {
				if haystack[i:i+len(needle)] == needle {
					return true
				}
			}
			return false
		}()
}
