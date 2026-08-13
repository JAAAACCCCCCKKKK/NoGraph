package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph/internal/srv/auth"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/testdb"
	"gorm.io/gorm"
)

// dbServer returns a Server wired to the real test database, skipping the test
// when TEST_DATABASE_URL is unset.
func dbServer(t *testing.T) (*Handler, *gorm.DB) {
	t.Helper()

	db := testdb.New(t)
	s := testHandler()
	s.DB = db
	return s, db
}

// seedUser inserts a user directly, standing in for a completed OAuth login.
func seedUser(t *testing.T, db *gorm.DB, email string) *models.User {
	t.Helper()

	user := models.User{Email: email, Name: strings.SplitN(email, "@", 2)[0]}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("seeding user: %v", err)
	}
	return &user
}

// seedToken mints a live token for a user and returns its plaintext.
func seedToken(t *testing.T, s *Handler, user *models.User) string {
	t.Helper()

	pat, _, err := s.issueToken(t.Context(), user, "test token", 3600)
	if err != nil {
		t.Fatalf("seeding token: %v", err)
	}
	return pat.Plaintext
}

func authedRequest(method, path, token, body string) *http.Request {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// TestIssueTokenPersistsOnlyTheHash is the core storage guarantee: the
// plaintext must exist nowhere in the database.
func TestIssueTokenPersistsOnlyTheHash(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "hash@example.com")

	pat, expiresAt, err := s.issueToken(t.Context(), user, "laptop", 3600)
	if err != nil {
		t.Fatalf("issuing token: %v", err)
	}
	if expiresAt == nil {
		t.Fatal("expected an expiry for a positive TTL")
	}

	var stored models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&stored).Error; err != nil {
		t.Fatalf("loading stored token: %v", err)
	}

	if stored.TokenHash != srvauth.HashToken(pat.Plaintext) {
		t.Error("stored hash does not match the issued token")
	}
	if strings.Contains(stored.TokenHash, pat.Plaintext) {
		t.Error("stored hash contains the plaintext")
	}
	// GORM must let Postgres fill the UUID default rather than sending a zero.
	if stored.ID.String() == "00000000-0000-0000-0000-000000000000" {
		t.Error("primary key was not populated by gen_random_uuid()")
	}

	// Nothing anywhere in the row should hold the secret.
	var raw map[string]any
	if err := db.Table("api_tokens").Where("id = ?", stored.ID).Take(&raw).Error; err != nil {
		t.Fatalf("reading raw row: %v", err)
	}
	for column, value := range raw {
		if str, ok := value.(string); ok && strings.Contains(str, pat.Plaintext) {
			t.Errorf("column %q stores the token plaintext", column)
		}
	}
}

// TestRequireAuthAcceptsAndRejects exercises the full lookup path, which no
// database-free test can reach.
func TestRequireAuthAcceptsAndRejects(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "auth@example.com")
	handler := newRouter(s)

	t.Run("accepts a live token", func(t *testing.T) {
		token := seedToken(t, s, user)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), user.Email) {
			t.Errorf("expected the authenticated user, got %s", rec.Body.String())
		}
	})

	t.Run("rejects a revoked token", func(t *testing.T) {
		token := seedToken(t, s, user)
		if err := db.Model(&models.APIToken{}).
			Where("token_hash = ?", srvauth.HashToken(token)).
			UpdateColumn("revoked_at", gorm.Expr("now()")).Error; err != nil {
			t.Fatalf("revoking: %v", err)
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for revoked token, got %d", rec.Code)
		}
	})

	t.Run("rejects an expired token", func(t *testing.T) {
		token := seedToken(t, s, user)
		if err := db.Model(&models.APIToken{}).
			Where("token_hash = ?", srvauth.HashToken(token)).
			UpdateColumn("expires_at", gorm.Expr("now() - interval '1 second'")).Error; err != nil {
			t.Fatalf("expiring: %v", err)
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for expired token, got %d", rec.Code)
		}
	})

	t.Run("rejects an unknown but well-formed token", func(t *testing.T) {
		other, err := srvauth.NewPAT()
		if err != nil {
			t.Fatalf("minting: %v", err)
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", other.Plaintext, ""))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unknown token, got %d", rec.Code)
		}
	})

	t.Run("records last use", func(t *testing.T) {
		token := seedToken(t, s, user)

		var before models.APIToken
		if err := db.Where("token_hash = ?", srvauth.HashToken(token)).First(&before).Error; err != nil {
			t.Fatalf("loading token: %v", err)
		}
		if before.LastUsedAt != nil {
			t.Fatal("expected last_used_at to start null")
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}

		var after models.APIToken
		if err := db.Where("token_hash = ?", srvauth.HashToken(token)).First(&after).Error; err != nil {
			t.Fatalf("reloading token: %v", err)
		}
		if after.LastUsedAt == nil {
			t.Error("expected last_used_at to be set after a request")
		}
	})
}

// TestLogoutRevokesServerSide proves logout is not merely cookie-clearing.
func TestLogoutRevokesServerSide(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, "logout@example.com")
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/logout", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from logout, got %d", rec.Code)
	}

	// The same token must now be dead.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected the token to be revoked, got %d", rec.Code)
	}
}
