package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/auth"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

const (
	// stateCookie carries the CSRF state between /login and /callback. It is
	// short-lived and scoped to /auth so it rides along with nothing else.
	stateCookie = "nograph_oauth_state"
	stateTTL    = 10 * time.Minute

	// sessionCookie holds the API token so a browser stays authenticated
	// without the user handling the token by hand.
	sessionCookie = "nograph_session"
)

// authRoutes mounts the authentication sub-router.
func (s *Server) authRoutes(r chi.Router) {
	r.Route("/auth", func(r chi.Router) {
		// Public: these are how a caller obtains a token in the first place.
		r.Get("/github/login", s.handleGitHubLogin)
		r.Get("/github/callback", s.handleGitHubCallback)
		r.Post("/exchange", s.handleExchange)

		// Protected: revoking or inspecting a token requires holding one.
		r.Group(func(r chi.Router) {
			r.Use(s.RequireAuth)
			r.Get("/me", s.handleMe)
			r.Post("/logout", s.handleLogout)

			// Token management sub-router (see tokens.go)
			s.tokenRoutes(r)
		})
	})
}

// github builds the provider from configured credentials. The callback path is
// fixed here and must match the GitHub OAuth app registration.
func (s *Server) github() *auth.GitHub {
	return auth.NewGitHub(
		s.Cfg.GitHubClientID,
		s.Cfg.GitHubClientSecret,
		s.Cfg.PublicBaseURL+"/auth/github/callback",
	)
}

// handleGitHubLogin starts the flow: mint a state token, remember it in a
// cookie, and bounce the browser to GitHub.
func (s *Server) handleGitHubLogin(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken()
	if err != nil {
		log.Printf("auth: generating state: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start login"})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     stateCookie,
		Value:    state,
		Path:     "/auth",
		MaxAge:   int(stateTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, s.github().AuthCodeURL(state), http.StatusTemporaryRedirect)
}

// tokenResponse is the one and only time a token's plaintext is transmitted.
type tokenResponse struct {
	Token     string     `json:"token"`
	TokenType string     `json:"token_type"`
	Prefix    string     `json:"prefix"`
	ExpiresAt *time.Time `json:"expires_at"`
	Warning   string     `json:"warning"`
}

// handleGitHubCallback verifies state, trades the code for a profile, resolves
// it to a local User, mints an API token, and returns it exactly once.
//
// This responds with the token rather than redirecting to /home on purpose: a
// redirect can only carry the secret in a query string or a fragment, and query
// strings are written to access logs, browser history, and Referer headers.
func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// The state cookie is single-use, whatever the outcome below.
	cookie, err := r.Cookie(stateCookie)
	s.clearCookie(w, stateCookie, "/auth")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "login session expired, please try again"})
		return
	}

	// Constant-time: state is a CSRF defence, so don't leak it through timing.
	if subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.URL.Query().Get("state"))) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid OAuth state"})
		return
	}

	// GitHub reports a user declining consent in the query string, not as a
	// transport error.
	if r.URL.Query().Get("error") != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "GitHub authorization was denied"})
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing authorization code"})
		return
	}

	profile, err := s.github().Authenticate(ctx, code)
	if err != nil {
		log.Printf("auth: authenticating with github: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not complete GitHub login"})
		return
	}

	user, err := s.resolveUser(ctx, profile)
	if err != nil {
		log.Printf("auth: resolving user: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not sign you in"})
		return
	}

	// SPA flow: hand back a single-use code the app can trade for a token over
	// a fetch it can actually read. No token exists yet, so nothing secret
	// travels in this redirect.
	if s.Cfg.SPARedirectURL != "" {
		handoff, err := s.issueHandoff(ctx, user)
		if err != nil {
			log.Printf("auth: issuing handoff: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not sign you in"})
			return
		}

		target := s.Cfg.SPARedirectURL + "?handoff=" + url.QueryEscape(handoff.Plaintext)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	pat, expiresAt, err := s.issueToken(ctx, user, "GitHub login", s.Cfg.TokenExpireSeconds)
	if err != nil {
		log.Printf("auth: issuing token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not sign you in"})
		return
	}

	// The cookie keeps browser navigation working; the body serves curl,
	// Postman, and apifox. Both carry the same token.
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    pat.Plaintext,
		Path:     "/",
		MaxAge:   s.Cfg.TokenExpireSeconds,
		HttpOnly: true,
		Secure:   s.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})

	writeJSON(w, http.StatusOK, tokenResponse{
		Token:     pat.Plaintext,
		TokenType: "Bearer",
		Prefix:    pat.Prefix,
		ExpiresAt: expiresAt,
		Warning:   "Copy this token now. It is stored only as a hash and cannot be shown again.",
	})
}

// issueToken mints a PAT for a user and persists its hash.
// ttlSeconds of zero or less mints a token that never expires.
func (s *Server) issueToken(ctx context.Context, user *models.User, name string, ttlSeconds int) (*auth.Secret, *time.Time, error) {
	pat, err := auth.NewPAT()
	if err != nil {
		return nil, nil, err
	}

	var expiresAt *time.Time
	if ttlSeconds > 0 {
		t := time.Now().UTC().Add(time.Duration(ttlSeconds) * time.Second)
		expiresAt = &t
	}

	record := models.APIToken{
		UserID:    user.ID,
		Name:      name,
		Prefix:    pat.Prefix,
		TokenHash: pat.Hash,
		ExpiresAt: expiresAt,
	}
	if err := s.DB.WithContext(ctx).Create(&record).Error; err != nil {
		return nil, nil, err
	}

	return pat, expiresAt, nil
}

// handoffTTL is deliberately short. The code is exchanged by the SPA within a
// page load of being issued, so a minute is generous.
const handoffTTL = time.Minute

// issueHandoff mints a single-use code tied to a user.
func (s *Server) issueHandoff(ctx context.Context, user *models.User) (*auth.Secret, error) {
	handoff, err := auth.NewHandoff()
	if err != nil {
		return nil, err
	}

	record := models.AuthHandoff{
		UserID:    user.ID,
		CodeHash:  handoff.Hash,
		ExpiresAt: time.Now().UTC().Add(handoffTTL),
	}
	if err := s.DB.WithContext(ctx).Create(&record).Error; err != nil {
		return nil, err
	}
	return handoff, nil
}

// exchangeRequest is the SPA's side of the handoff.
type exchangeRequest struct {
	Handoff string `json:"handoff"`
}

// handleExchange trades a single-use handoff code for a freshly minted token.
//
// Every failure returns the same opaque 401, for the same reason RequireAuth
// does: distinguishing "unknown" from "already used" from "expired" would tell
// an attacker whether a guessed code ever existed.
func (s *Server) handleExchange(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req exchangeRequest
	// Cap the body: this endpoint is unauthenticated, so it must not accept an
	// arbitrarily large payload.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	// Reject anything not even shaped like a handoff code before querying.
	if !strings.HasPrefix(req.Handoff, auth.HandoffPrefix) {
		writeExchangeRejected(w)
		return
	}

	now := time.Now().UTC()
	codeHash := auth.HashToken(req.Handoff)

	// Claim the code with a conditional UPDATE. This is the single-use
	// guarantee: two concurrent exchanges both run this statement, but only one
	// can match consumed_at IS NULL, so exactly one sees RowsAffected == 1.
	res := s.DB.WithContext(ctx).Model(&models.AuthHandoff{}).
		Where("code_hash = ? AND consumed_at IS NULL AND expires_at > ?", codeHash, now).
		UpdateColumn("consumed_at", now)
	if res.Error != nil {
		log.Printf("auth: claiming handoff: %v", res.Error)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not complete login"})
		return
	}
	if res.RowsAffected != 1 {
		writeExchangeRejected(w)
		return
	}

	// Safe to read now: the conditional UPDATE above already claimed this row.
	var handoff models.AuthHandoff
	if err := s.DB.WithContext(ctx).Where("code_hash = ?", codeHash).First(&handoff).Error; err != nil {
		log.Printf("auth: loading claimed handoff: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not complete login"})
		return
	}

	var user models.User
	if err := s.DB.WithContext(ctx).First(&user, "id = ?", handoff.UserID).Error; err != nil {
		writeExchangeRejected(w)
		return
	}

	pat, expiresAt, err := s.issueToken(ctx, &user, "SPA login", s.Cfg.TokenExpireSeconds)
	if err != nil {
		log.Printf("auth: issuing token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not complete login"})
		return
	}

	writeJSON(w, http.StatusOK, tokenResponse{
		Token:     pat.Plaintext,
		TokenType: "Bearer",
		Prefix:    pat.Prefix,
		ExpiresAt: expiresAt,
		Warning:   "Store this token. It is kept only as a hash and cannot be retrieved again.",
	})
}

func writeExchangeRejected(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error": "invalid or expired handoff code",
	})
}

// handleMe returns the authenticated user. It exists mainly so a client can
// confirm a token works.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		// Unreachable behind RequireAuth; treated as a failure rather than a
		// nil dereference if the middleware is ever detached.
		writeUnauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

// handleLogout revokes the token that authenticated this request, so logging
// out actually invalidates the credential server-side.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearCookie(w, sessionCookie, "/")

	token, err := tokenFromRequest(r)
	if err != nil {
		// RequireAuth already validated it, so this cannot normally happen.
		writeJSON(w, http.StatusOK, map[string]string{"message": "Logged out"})
		return
	}

	now := time.Now().UTC()
	if err := s.DB.WithContext(r.Context()).
		Model(&models.APIToken{}).
		Where("token_hash = ? AND revoked_at IS NULL", auth.HashToken(token)).
		UpdateColumn("revoked_at", now).Error; err != nil {
		log.Printf("auth: revoking token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not log out"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"message": "Logged out"})
}

// resolveUser maps an external profile to a local User, creating one on first
// login. The (provider, provider_user_id) unique index is the authority on
// identity, so a repeat login always finds the existing row.
func (s *Server) resolveUser(ctx context.Context, profile *auth.Profile) (*models.User, error) {
	// Two concurrent first-logins for the same account can race between the
	// lookup and the insert. The loser hits the unique index, and the retry
	// falls into the lookup path.
	for attempt := 0; attempt < 2; attempt++ {
		var user models.User
		err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var identity models.OAuthIdentity
			err := tx.Where("provider = ? AND provider_user_id = ?",
				auth.ProviderGitHub, profile.ProviderUserID).First(&identity).Error

			switch {
			case err == nil:
				return tx.First(&user, "id = ?", identity.UserID).Error
			case !errors.Is(err, gorm.ErrRecordNotFound):
				return err
			}

			user = models.User{Email: profile.Email, Name: profile.Name}
			if err := tx.Create(&user).Error; err != nil {
				return err
			}
			return tx.Create(&models.OAuthIdentity{
				UserID:         user.ID,
				Provider:       auth.ProviderGitHub,
				ProviderUserID: profile.ProviderUserID,
			}).Error
		})

		if err == nil {
			return &user, nil
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
	}

	return nil, errors.New("could not resolve user after unique-violation retry")
}

// isUniqueViolation reports whether err is a Postgres unique-constraint
// violation (SQLSTATE 23505). The interface assertion avoids importing pgx
// directly, which is only an indirect dependency here.
func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

// secureCookies marks cookies Secure whenever the service is served over TLS.
func (s *Server) secureCookies() bool {
	return strings.HasPrefix(s.Cfg.PublicBaseURL, "https://")
}

func (s *Server) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})
}

// randomToken returns 32 bytes of URL-safe randomness.
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
