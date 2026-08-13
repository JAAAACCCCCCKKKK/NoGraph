// Package auth exposes the HTTP surface for logging in and managing API
// tokens. The OAuth mechanics and token primitives it drives live in
// internal/srv/auth, imported here as srvauth; this package owns only routes,
// cookies, and the database work that turns a provider profile into a session.
package auth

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

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph/internal/srv/auth"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

const (
	// stateCookie carries the CSRF state between /login and /callback. It is
	// short-lived and scoped to /auth so it rides along with nothing else.
	stateCookie = "nograph_oauth_state"
	stateTTL    = 10 * time.Minute
)

// Handler serves the /auth routes.
type Handler struct {
	DB  *gorm.DB
	Cfg *config.Config
}

// New builds the handler from the dependencies it needs.
func New(db *gorm.DB, cfg *config.Config) *Handler {
	return &Handler{DB: db, Cfg: cfg}
}

// Routes mounts the authentication sub-router.
func (h *Handler) Routes(r chi.Router) {
	r.Route("/auth", func(r chi.Router) {
		// Public: these are how a caller obtains a token in the first place.
		r.Get("/github/login", h.handleGitHubLogin)
		r.Get("/github/callback", h.handleGitHubCallback)
		r.Post("/exchange", h.handleExchange)

		// Protected: revoking or inspecting a token requires holding one.
		r.Group(func(r chi.Router) {
			r.Use(authz.RequireAuth(h.DB))
			r.Get("/me", h.handleMe)
			r.Post("/logout", h.handleLogout)

			// Token management sub-router (see tokens.go)
			h.tokenRoutes(r)
		})
	})
}

// github builds the provider from configured credentials. The callback path is
// fixed here and must match the GitHub OAuth app registration.
func (h *Handler) github() *srvauth.GitHub {
	return srvauth.NewGitHub(
		h.Cfg.GitHubClientID,
		h.Cfg.GitHubClientSecret,
		h.Cfg.PublicBaseURL+"/auth/github/callback",
	)
}

// handleGitHubLogin starts the flow: mint a state token, remember it in a
// cookie, and bounce the browser to GitHub.
func (h *Handler) handleGitHubLogin(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken()
	if err != nil {
		log.Printf("auth: generating state: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not start login")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     stateCookie,
		Value:    state,
		Path:     "/auth",
		MaxAge:   int(stateTTL.Seconds()),
		HttpOnly: true,
		Secure:   h.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, h.github().AuthCodeURL(state), http.StatusTemporaryRedirect)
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
func (h *Handler) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// The state cookie is single-use, whatever the outcome below.
	cookie, err := r.Cookie(stateCookie)
	h.clearCookie(w, stateCookie, "/auth")
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "login session expired, please try again")
		return
	}

	// Constant-time: state is a CSRF defence, so don't leak it through timing.
	if subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.URL.Query().Get("state"))) != 1 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid OAuth state")
		return
	}

	// GitHub reports a user declining consent in the query string, not as a
	// transport error.
	if r.URL.Query().Get("error") != "" {
		httpx.WriteError(w, http.StatusBadRequest, "GitHub authorization was denied")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		httpx.WriteError(w, http.StatusBadRequest, "missing authorization code")
		return
	}

	profile, err := h.github().Authenticate(ctx, code)
	if err != nil {
		log.Printf("auth: authenticating with github: %v", err)
		httpx.WriteError(w, http.StatusBadGateway, "could not complete GitHub login")
		return
	}

	user, err := h.resolveUser(ctx, profile)
	if err != nil {
		log.Printf("auth: resolving user: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not sign you in")
		return
	}

	// SPA flow: hand back a single-use code the app can trade for a token over
	// a fetch it can actually read. No token exists yet, so nothing secret
	// travels in this redirect.
	if h.Cfg.SPARedirectURL != "" {
		handoff, err := h.issueHandoff(ctx, user)
		if err != nil {
			log.Printf("auth: issuing handoff: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not sign you in")
			return
		}

		target := h.Cfg.SPARedirectURL + "?handoff=" + url.QueryEscape(handoff.Plaintext)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	pat, expiresAt, err := h.issueToken(ctx, user, "GitHub login", h.Cfg.TokenExpireSeconds)
	if err != nil {
		log.Printf("auth: issuing token: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not sign you in")
		return
	}

	// The cookie keeps browser navigation working; the body serves curl,
	// Postman, and apifox. Both carry the same token.
	http.SetCookie(w, &http.Cookie{
		Name:     authz.SessionCookie,
		Value:    pat.Plaintext,
		Path:     "/",
		MaxAge:   h.Cfg.TokenExpireSeconds,
		HttpOnly: true,
		Secure:   h.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})

	httpx.WriteJSON(w, http.StatusOK, tokenResponse{
		Token:     pat.Plaintext,
		TokenType: "Bearer",
		Prefix:    pat.Prefix,
		ExpiresAt: expiresAt,
		Warning:   "Copy this token now. It is stored only as a hash and cannot be shown again.",
	})
}

// issueToken mints a PAT for a user and persists its hash.
// ttlSeconds of zero or less mints a token that never expires.
func (h *Handler) issueToken(ctx context.Context, user *models.User, name string, ttlSeconds int) (*srvauth.Secret, *time.Time, error) {
	pat, err := srvauth.NewPAT()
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
	if err := h.DB.WithContext(ctx).Create(&record).Error; err != nil {
		return nil, nil, err
	}

	return pat, expiresAt, nil
}

// handoffTTL is deliberately short. The code is exchanged by the SPA within a
// page load of being issued, so a minute is generous.
const handoffTTL = time.Minute

// issueHandoff mints a single-use code tied to a user.
func (h *Handler) issueHandoff(ctx context.Context, user *models.User) (*srvauth.Secret, error) {
	handoff, err := srvauth.NewHandoff()
	if err != nil {
		return nil, err
	}

	record := models.AuthHandoff{
		UserID:    user.ID,
		CodeHash:  handoff.Hash,
		ExpiresAt: time.Now().UTC().Add(handoffTTL),
	}
	if err := h.DB.WithContext(ctx).Create(&record).Error; err != nil {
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
func (h *Handler) handleExchange(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req exchangeRequest
	// Cap the body: this endpoint is unauthenticated, so it must not accept an
	// arbitrarily large payload.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Reject anything not even shaped like a handoff code before querying.
	if !strings.HasPrefix(req.Handoff, srvauth.HandoffPrefix) {
		writeExchangeRejected(w)
		return
	}

	now := time.Now().UTC()
	codeHash := srvauth.HashToken(req.Handoff)

	// Claim the code with a conditional UPDATE. This is the single-use
	// guarantee: two concurrent exchanges both run this statement, but only one
	// can match consumed_at IS NULL, so exactly one sees RowsAffected == 1.
	res := h.DB.WithContext(ctx).Model(&models.AuthHandoff{}).
		Where("code_hash = ? AND consumed_at IS NULL AND expires_at > ?", codeHash, now).
		UpdateColumn("consumed_at", now)
	if res.Error != nil {
		log.Printf("auth: claiming handoff: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not complete login")
		return
	}
	if res.RowsAffected != 1 {
		writeExchangeRejected(w)
		return
	}

	// Safe to read now: the conditional UPDATE above already claimed this row.
	var handoff models.AuthHandoff
	if err := h.DB.WithContext(ctx).Where("code_hash = ?", codeHash).First(&handoff).Error; err != nil {
		log.Printf("auth: loading claimed handoff: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not complete login")
		return
	}

	var user models.User
	if err := h.DB.WithContext(ctx).First(&user, "id = ?", handoff.UserID).Error; err != nil {
		writeExchangeRejected(w)
		return
	}

	pat, expiresAt, err := h.issueToken(ctx, &user, "SPA login", h.Cfg.TokenExpireSeconds)
	if err != nil {
		log.Printf("auth: issuing token: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not complete login")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, tokenResponse{
		Token:     pat.Plaintext,
		TokenType: "Bearer",
		Prefix:    pat.Prefix,
		ExpiresAt: expiresAt,
		Warning:   "Store this token. It is kept only as a hash and cannot be retrieved again.",
	})
}

func writeExchangeRejected(w http.ResponseWriter) {
	httpx.WriteError(w, http.StatusUnauthorized, "invalid or expired handoff code")
}

// handleMe returns the authenticated user. It exists mainly so a client can
// confirm a token works.
func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	user, ok := authz.UserFromContext(r.Context())
	if !ok {
		// Unreachable behind RequireAuth; treated as a failure rather than a
		// nil dereference if the middleware is ever detached.
		authz.WriteUnauthorized(w)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, user)
}

// handleLogout revokes the token that authenticated this request, so logging
// out actually invalidates the credential server-side.
func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	h.clearCookie(w, authz.SessionCookie, "/")

	token, err := authz.TokenFromRequest(r)
	if err != nil {
		// RequireAuth already validated it, so this cannot normally happen.
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Logged out"})
		return
	}

	now := time.Now().UTC()
	if err := h.DB.WithContext(r.Context()).
		Model(&models.APIToken{}).
		Where("token_hash = ? AND revoked_at IS NULL", srvauth.HashToken(token)).
		UpdateColumn("revoked_at", now).Error; err != nil {
		log.Printf("auth: revoking token: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not log out")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Logged out"})
}

// resolveUser maps an external profile to a local User, creating one on first
// login. The (provider, provider_user_id) unique index is the authority on
// identity, so a repeat login always finds the existing row.
func (h *Handler) resolveUser(ctx context.Context, profile *srvauth.Profile) (*models.User, error) {
	// Two concurrent first-logins for the same account can race between the
	// lookup and the insert. The loser hits the unique index, and the retry
	// falls into the lookup path.
	for attempt := 0; attempt < 2; attempt++ {
		var user models.User
		err := h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var identity models.OAuthIdentity
			err := tx.Where("provider = ? AND provider_user_id = ?",
				srvauth.ProviderGitHub, profile.ProviderUserID).First(&identity).Error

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
				Provider:       srvauth.ProviderGitHub,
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
func (h *Handler) secureCookies() bool {
	return strings.HasPrefix(h.Cfg.PublicBaseURL, "https://")
}

func (h *Handler) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.secureCookies(),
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
