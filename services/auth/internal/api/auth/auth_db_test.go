package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"gorm.io/gorm"
)

// TestResolveUserIsIdempotent: a repeat login must find the existing user, not
// create a second one. This is what the (provider, provider_user_id) unique
// index is for.
func TestResolveUserIsIdempotent(t *testing.T) {
	s, db := dbServer(t)

	profile := &srvauth.Profile{ProviderUserID: "12345"}

	first, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", profile)
	if err != nil {
		t.Fatalf("first login: %v", err)
	}
	second, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", profile)
	if err != nil {
		t.Fatalf("second login: %v", err)
	}

	if first.User.ID != second.User.ID {
		t.Errorf("a repeat request created a second user: %s vs %s", first.User.ID, second.User.ID)
	}

	var users int64
	db.Model(&models.User{}).Count(&users)
	if users != 1 {
		t.Errorf("expected exactly 1 user, got %d", users)
	}
}

// TestResolveUserSurvivesConcurrentFirstLogin exercises the retry path in
// resolveUser. Without the unique index and the SQLSTATE 23505 retry, this
// produces duplicate users.
func TestResolveUserSurvivesConcurrentFirstLogin(t *testing.T) {
	s, db := dbServer(t)

	profile := &srvauth.Profile{ProviderUserID: "99999"}

	const attempts = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ids     = make(map[string]bool)
		failure error
	)

	wg.Add(attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			defer wg.Done()
			resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", profile)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failure = err
				return
			}
			ids[resolved.User.ID.String()] = true
		}()
	}
	wg.Wait()

	if failure != nil {
		t.Fatalf("a concurrent login failed: %v", failure)
	}
	if len(ids) != 1 {
		t.Errorf("concurrent first-logins produced %d distinct users, want 1", len(ids))
	}

	var identities int64
	db.Model(&models.OAuthIdentity{}).Count(&identities)
	if identities != 1 {
		t.Errorf("expected exactly 1 oauth identity, got %d", identities)
	}
}

// TestOAuthIdentityUniqueConstraintIsEnforced checks the constraint at the
// database level, not just in the struct tag.
func TestOAuthIdentityUniqueConstraintIsEnforced(t *testing.T) {
	_, db := dbServer(t)

	user := seedUser(t, db, 5)
	identity := models.OAuthIdentity{UserID: user.ID, Provider: "github", ProviderUserID: "555"}
	if err := db.Create(&identity).Error; err != nil {
		t.Fatalf("first insert: %v", err)
	}

	duplicate := models.OAuthIdentity{UserID: user.ID, Provider: "github", ProviderUserID: "555"}
	err := db.Create(&duplicate).Error
	if err == nil {
		t.Fatal("expected the unique constraint to reject a duplicate (provider, provider_user_id)")
	}
	if !isUniqueViolation(err) {
		t.Errorf("expected SQLSTATE 23505, got %v", err)
	}

	// The same provider_user_id under a different provider is fine: the
	// constraint is composite, not on provider_user_id alone.
	other := models.OAuthIdentity{UserID: user.ID, Provider: "gitlab", ProviderUserID: "555"}
	if err := db.Create(&other).Error; err != nil {
		t.Errorf("composite constraint wrongly rejected a different provider: %v", err)
	}
}

// TestHandoffExchangeIsSingleUse is the guarantee the conditional UPDATE exists
// to provide: concurrent exchanges of one code yield exactly one token.
func TestHandoffExchangeIsSingleUse(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	user := seedUser(t, db, 5)

	handoff, err := s.issueHandoff(t.Context(), user, issueIntent{Name: "handoff token"}, nil)
	if err != nil {
		t.Fatalf("issuing handoff: %v", err)
	}
	body := `{"handoff":"` + handoff.Plaintext + `"}`

	const attempts = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
		codes     []int
	)

	wg.Add(attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/auth/exchange", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(rec, req)

			mu.Lock()
			defer mu.Unlock()
			codes = append(codes, rec.Code)
			if rec.Code == http.StatusOK {
				successes++
			}
		}()
	}
	wg.Wait()

	if successes != 1 {
		t.Fatalf("expected exactly 1 successful exchange, got %d (codes: %v)", successes, codes)
	}

	var tokens int64
	db.Model(&models.APIToken{}).Count(&tokens)
	if tokens != 1 {
		t.Errorf("expected exactly 1 token minted, got %d", tokens)
	}
}

// TestHandoffExchangeRejectsReuseAndExpiry covers the sequential cases.
func TestHandoffExchangeRejectsReuseAndExpiry(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	user := seedUser(t, db, 5)

	t.Run("a second exchange is rejected", func(t *testing.T) {
		handoff, err := s.issueHandoff(t.Context(), user, issueIntent{Name: "handoff token"}, nil)
		if err != nil {
			t.Fatalf("issuing handoff: %v", err)
		}
		body := `{"handoff":"` + handoff.Plaintext + `"}`

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/exchange", strings.NewReader(body))
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("first exchange failed: %d (%s)", rec.Code, rec.Body.String())
		}

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/auth/exchange", strings.NewReader(body))
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on reuse, got %d", rec.Code)
		}
	})

	t.Run("an expired code is rejected", func(t *testing.T) {
		handoff, err := s.issueHandoff(t.Context(), user, issueIntent{Name: "handoff token"}, nil)
		if err != nil {
			t.Fatalf("issuing handoff: %v", err)
		}
		if err := db.Model(&models.AuthHandoff{}).
			Where("code_hash = ?", srvauth.HashToken(handoff.Plaintext)).
			UpdateColumn("expires_at", gorm.Expr("now() - interval '1 second'")).Error; err != nil {
			t.Fatalf("expiring handoff: %v", err)
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/exchange",
			strings.NewReader(`{"handoff":"`+handoff.Plaintext+`"}`))
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for an expired code, got %d", rec.Code)
		}
	})
}

// TestExchangeMintsTokenForTheRightUser guards against the handoff resolving to
// somebody else's account.
func TestExchangeMintsTokenForTheRightUser(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	seedUser(t, db, 5)
	target := seedUser(t, db, 5)

	handoff, err := s.issueHandoff(t.Context(), target, issueIntent{Name: "handoff token"}, nil)
	if err != nil {
		t.Fatalf("issuing handoff: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/exchange",
		strings.NewReader(`{"handoff":"`+handoff.Plaintext+`"}`))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange failed: %d (%s)", rec.Code, rec.Body.String())
	}

	minted, _ := decodeJSON(t, rec)["token"].(string)
	if minted == "" {
		t.Fatal("no token returned")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", minted, ""))
	if !strings.Contains(rec.Body.String(), target.ID.String()) {
		t.Errorf("token belongs to the wrong user: %s", rec.Body.String())
	}
}
