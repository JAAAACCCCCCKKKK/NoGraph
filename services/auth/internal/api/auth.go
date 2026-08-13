package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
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

	// sessionCookie holds the signed JWT after a successful login.
	sessionCookie = "nograph_session"

	// homePath is where a completed login lands.
	homePath = "/home"
)

// authRoutes mounts the authentication sub-router.
func (s *Server) authRoutes(r chi.Router) {
	r.Route("/auth", func(r chi.Router) {
		r.Get("/github/login", s.handleGitHubLogin)
		r.Get("/github/callback", s.handleGitHubCallback)
		r.Post("/logout", s.handleLogout)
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

func (s *Server) tokens() *auth.TokenIssuer {
	return auth.NewTokenIssuer(s.Cfg.JWTSecret, s.Cfg.JWTExpireSeconds)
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

// handleGitHubCallback verifies state, trades the code for a profile, resolves
// it to a local User, and issues the session cookie.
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

	signed, err := s.tokens().Issue(user.ID)
	if err != nil {
		log.Printf("auth: issuing token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not sign you in"})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    signed,
		Path:     "/",
		MaxAge:   s.Cfg.JWTExpireSeconds,
		HttpOnly: true,
		Secure:   s.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, homePath, http.StatusFound)
}

// handleLogout clears the session cookie. The JWT itself stays valid until it
// expires; see the note in AGENTS.md about stateless sessions.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearCookie(w, sessionCookie, "/")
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
