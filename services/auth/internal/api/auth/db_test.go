package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/testdb"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// dbServer returns a Server wired to the real test database, skipping the test
// when TEST_DATABASE_URL is unset.
func dbServer(t *testing.T) (*Handler, *gorm.DB) {
	t.Helper()

	db := testdb.New(t)
	s := testHandler(t)
	s.DB = db
	s.Toucher = authz.NewToucher(db)
	return s, db
}

// flushTouches makes the buffered last_used_at writes readable now. They are
// batched off the request path (see authz.Toucher), so a test that asserts on
// the column has to drain the batch first rather than race the timer.
func flushTouches(t *testing.T, s *Handler) {
	t.Helper()
	s.Toucher.Flush()
}

// seedUser inserts a user directly, standing in for a completed OAuth login.
// There is nothing to identify them with any more, so the quota is the only
// thing worth varying between tests.
func seedUser(t *testing.T, db *gorm.DB, maxTokens int) *models.User {
	t.Helper()

	user := models.User{MaxTokens: maxTokens}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("seeding user: %v", err)
	}
	return &user
}

// permissionID looks up a permission in the catalog seeded by migration.
func permissionID(t *testing.T, db *gorm.DB, name string) uuid.UUID {
	t.Helper()

	var permission models.Permission
	if err := db.Where("name = ?", name).First(&permission).Error; err != nil {
		t.Fatalf("looking up permission %q: %v", name, err)
	}
	return permission.ID
}

// grantToAccount raises a user's ceiling, standing in for the DB-side grant
// that is the only way privilege enters the system.
func grantToAccount(t *testing.T, db *gorm.DB, user *models.User, names ...string) {
	t.Helper()

	for _, name := range names {
		row := models.UserPermission{UserID: user.ID, PermissionID: permissionID(t, db, name)}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("granting %q: %v", name, err)
		}
	}
}

// seedMinter returns a user whose ceiling already holds the named permissions.
func seedMinter(t *testing.T, db *gorm.DB, names ...string) *models.User {
	t.Helper()

	user := seedUser(t, db, 5)
	grantToAccount(t, db, user, names...)
	return user
}

// seedToken mints a live token for a user, requesting the named permissions.
// Anything above the user's ceiling is dropped by issueToken, exactly as it
// would be for a real request.
func seedToken(t *testing.T, s *Handler, user *models.User, permissions ...string) string {
	t.Helper()

	pat, _, err := s.issueToken(t.Context(), user.ID,
		issueIntent{Name: "test token", Permissions: permissions})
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
	user := seedUser(t, db, 5)

	pat, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "laptop"})
	if err != nil {
		t.Fatalf("issuing token: %v", err)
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

// TestUsersTableHoldsNoPersonalData guards the anonymity property at the
// schema level, where it actually lives. A future migration that reintroduces
// an email or name column should fail here rather than in review.
func TestUsersTableHoldsNoPersonalData(t *testing.T) {
	_, db := dbServer(t)

	var columns []string
	if err := db.Raw(
		`SELECT column_name FROM information_schema.columns WHERE table_name = 'users'`,
	).Scan(&columns).Error; err != nil {
		t.Fatalf("reading users columns: %v", err)
	}

	// recovery_codes is allowed because it holds SHA-256 hashes, which identify
	// nobody. Anything added here must clear the same bar.
	allowed := map[string]bool{
		"id": true, "max_tokens": true, "created_at": true, "recovery_codes": true,
	}
	for _, column := range columns {
		if !allowed[column] {
			t.Errorf("users has an unexpected column %q: this table must hold nothing identifying", column)
		}
	}
}

// TestRequireAuthAcceptsAndRejects exercises the full lookup path, which no
// database-free test can reach.
func TestRequireAuthAcceptsAndRejects(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 20)
	handler := newRouter(s)

	t.Run("accepts a live token", func(t *testing.T) {
		token := seedToken(t, s, user)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), user.ID.String()) {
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
		flushTouches(t, s)

		var after models.APIToken
		if err := db.Where("token_hash = ?", srvauth.HashToken(token)).First(&after).Error; err != nil {
			t.Fatalf("reloading token: %v", err)
		}
		if after.LastUsedAt == nil {
			t.Error("expected last_used_at to be set after a request")
		}
	})
}

// TestTokensDoNotExpire pins the decision that revocation is the only thing
// that ends a token, so a token minted long ago still authenticates.
func TestTokensDoNotExpire(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	if err := db.Model(&models.APIToken{}).
		Where("token_hash = ?", srvauth.HashToken(token)).
		UpdateColumn("created_at", gorm.Expr("now() - interval '10 years'")).Error; err != nil {
		t.Fatalf("ageing token: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("a ten-year-old token should still work, got %d", rec.Code)
	}
}

// TestNoLoginOrLogoutRoutes documents that there is no session concept: the
// provider is contacted only to issue a token, so neither verb exists.
func TestNoLoginOrLogoutRoutes(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	for _, path := range []string{"/auth/logout", "/auth/github/login"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodPost, path, token, ""))
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("expected %s to be gone, got %d", path, rec.Code)
		}
	}

	// And the token is untouched by the attempts.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("token should still be live, got %d", rec.Code)
	}
}

// TokenExists is what lets chat refuse a room member nobody is: a token exists
// from issue until deletion, revoked or not, and an ID never issued does not.
func TestTokenExistsFromIssueUntilDeletion(t *testing.T) {
	s, db := dbServer(t)
	user := seedUser(t, db, 5)
	plaintext := seedToken(t, s, user)

	var tok models.APIToken
	if err := db.Where("token_hash = ?", srvauth.HashToken(plaintext)).First(&tok).Error; err != nil {
		t.Fatalf("loading seeded token: %v", err)
	}
	exists := func(id uuid.UUID) bool {
		t.Helper()
		ok, err := s.TokenExists(t.Context(), id)
		if err != nil {
			t.Fatalf("TokenExists: %v", err)
		}
		return ok
	}

	if !exists(tok.ID) {
		t.Error("an issued token does not exist")
	}
	if err := db.Model(&tok).UpdateColumn("revoked_at", gorm.Expr("now()")).Error; err != nil {
		t.Fatalf("revoking: %v", err)
	}
	if !exists(tok.ID) {
		t.Error("a revoked token stopped existing; it still holds its slot")
	}
	if err := db.Delete(&tok).Error; err != nil {
		t.Fatalf("deleting: %v", err)
	}
	if exists(tok.ID) {
		t.Error("a deleted token still exists")
	}
	if exists(uuid.New()) {
		t.Error("an ID never issued exists")
	}
}
