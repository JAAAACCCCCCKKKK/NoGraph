package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authcache"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// dbServerWithRedis is dbServer plus a miniredis-backed AuthCache, for tests
// that need to observe caching and eager revocation, not just the
// database-only fallback path dbServer's tests exercise.
func dbServerWithRedis(t *testing.T) (*Handler, *gorm.DB) {
	t.Helper()

	s, db := dbServer(t)

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	s.Redis = client
	s.AuthCache = authcache.New(client, time.Minute)
	return s, db
}

// TestSuccessfulAuthPopulatesCache is the reduce-DB-queries half: a live
// request must leave a usable entry behind, keyed by the token's hash, so
// the next request for the same token can skip the token-by-hash lookup and
// the permission join.
func TestSuccessfulAuthPopulatesCache(t *testing.T) {
	s, db := dbServerWithRedis(t)
	user := seedMinter(t, db, models.PermTokensRevoke)
	handler := newRouter(s)
	token := seedToken(t, s, user, models.PermTokensRevoke)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	var record models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&record).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token))
	if !ok {
		t.Fatal("expected the token to be cached after a successful request")
	}
	if !entry.Valid {
		t.Error("expected the cached entry to be valid")
	}
	if entry.UserID != user.ID {
		t.Errorf("cached user = %s, want %s", entry.UserID, user.ID)
	}
	if entry.TokenID != record.ID {
		t.Errorf("cached token id = %s, want %s", entry.TokenID, record.ID)
	}
	if !entry.Permissions[models.PermTokensRevoke] {
		t.Errorf("expected cached permissions to include %s, got %v", models.PermTokensRevoke, entry.Permissions)
	}
}

// TestCachedTokenIsRejectedImmediatelyAfterRevoke is the revocation-list
// half: a token already cached as valid must stop authenticating on the very
// next request after it is revoked through the API, with no wait for the
// cache's TTL to lapse.
func TestCachedTokenIsRejectedImmediatelyAfterRevoke(t *testing.T) {
	s, db := dbServerWithRedis(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	// Prime the cache.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token)); !ok {
		t.Fatal("expected the token to be cached before revoking it")
	}

	var record models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&record).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}
	moderator := seedMinter(t, db, models.PermTokensRevoke)
	moderatorToken := seedToken(t, s, moderator, models.PermTokensRevoke)

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodPost, "/auth/tokens/"+record.ID.String()+"/revoke", moderatorToken, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The cache entry itself must already say invalid...
	entry, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token))
	if !ok {
		t.Fatal("expected an entry to still be cached (a tombstone) after revoke")
	}
	if entry.Valid {
		t.Error("expected Invalidate to have flipped the cached entry to invalid")
	}

	// ...and a request must be rejected from it, with no TTL wait.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected the cached token to be rejected right after revoke, got %d", rec.Code)
	}
}

// TestCachedTokenIsRejectedImmediatelyAfterDelete is the same guarantee for
// the other path that ends a token's life: a hard delete.
func TestCachedTokenIsRejectedImmediatelyAfterDelete(t *testing.T) {
	s, db := dbServerWithRedis(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d (%s)", rec.Code, rec.Body.String())
	}

	var record models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&record).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+record.ID.String(), token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from delete, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected the cached token to be rejected right after delete, got %d", rec.Code)
	}
}

// TestLastUsedUpdatesOnCachedRequestToo guards the touch() refactor: it now
// keys off the token's hash instead of a loaded row's ID specifically so it
// keeps working when identity comes from cache rather than the database.
func TestLastUsedUpdatesOnCachedRequestToo(t *testing.T) {
	s, db := dbServerWithRedis(t)
	user := seedUser(t, db, 5)
	handler := newRouter(s)
	token := seedToken(t, s, user)

	// First request: cache miss, populates the cache.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	flushTouches(t, s)

	var before models.APIToken
	if err := db.Where("token_hash = ?", srvauth.HashToken(token)).First(&before).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}
	if before.LastUsedAt == nil {
		t.Fatal("expected last_used_at to be set after the first request")
	}
	firstTouch := *before.LastUsedAt

	time.Sleep(5 * time.Millisecond)

	// Second request: cache hit.
	if _, ok := s.AuthCache.Get(t.Context(), srvauth.HashToken(token)); !ok {
		t.Fatal("expected the second request to be servable from cache")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	flushTouches(t, s)

	var after models.APIToken
	if err := db.Where("token_hash = ?", srvauth.HashToken(token)).First(&after).Error; err != nil {
		t.Fatalf("reloading token: %v", err)
	}
	if after.LastUsedAt == nil || !after.LastUsedAt.After(firstTouch) {
		t.Error("expected last_used_at to advance on a cache-hit request too")
	}
}
