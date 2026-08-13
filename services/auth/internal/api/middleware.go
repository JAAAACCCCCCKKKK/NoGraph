package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/auth"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"gorm.io/gorm"
)

// contextKey is unexported so no other package can collide with our context
// values or forge one.
type contextKey int

const userContextKey contextKey = iota

// errUnauthenticated is the single failure returned for every rejection reason.
// Callers must not learn whether a token was unknown, revoked, expired, or
// belonged to a deleted user — that distinction is an oracle for an attacker.
var errUnauthenticated = errors.New("unauthenticated")

// RequireAuth rejects any request that does not carry a live API token.
// Handlers wrapped by it can rely on UserFromContext returning a user.
func (s *Server) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := tokenFromRequest(r)
		if err != nil {
			writeUnauthorized(w)
			return
		}

		user, record, err := s.authenticateToken(r.Context(), token)
		if err != nil {
			writeUnauthorized(w)
			return
		}

		s.touchToken(record)

		ctx := context.WithValue(r.Context(), userContextKey, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// UserFromContext returns the authenticated user attached by RequireAuth.
func UserFromContext(ctx context.Context) (*models.User, bool) {
	user, ok := ctx.Value(userContextKey).(*models.User)
	return user, ok
}

// tokenFromRequest prefers the Authorization header, which is what curl,
// Postman, and apifox send, and falls back to the session cookie so a browser
// that completed the OAuth flow stays authenticated without scripting.
func tokenFromRequest(r *http.Request) (string, error) {
	if header := r.Header.Get("Authorization"); header != "" {
		return auth.ParseBearer(header)
	}

	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return "", auth.ErrMalformedToken
	}
	return cookie.Value, nil
}

// authenticateToken resolves a plaintext token to its owner.
//
// Identity comes from the token alone: the presented secret is hashed, the hash
// is looked up, and the row names the user. Nothing client-supplied — an email,
// a user ID, a username — is consulted or trusted, because the token already
// proves everything such a field could claim.
func (s *Server) authenticateToken(ctx context.Context, plaintext string) (*models.User, *models.APIToken, error) {
	var record models.APIToken
	err := s.DB.WithContext(ctx).
		Where("token_hash = ?", auth.HashToken(plaintext)).
		First(&record).Error
	if err != nil {
		return nil, nil, errUnauthenticated
	}

	if !record.IsUsable(time.Now().UTC()) {
		return nil, nil, errUnauthenticated
	}

	// A token whose user no longer exists must not authenticate, even though
	// the ON DELETE CASCADE should already have removed it.
	var user models.User
	if err := s.DB.WithContext(ctx).First(&user, "id = ?", record.UserID).Error; err != nil {
		return nil, nil, errUnauthenticated
	}

	return &user, &record, nil
}

// touchToken records last use. It is best-effort: a failed bookkeeping write
// must never reject an otherwise valid request, and it deliberately runs
// outside the request context so a client disconnect does not cancel it.
func (s *Server) touchToken(record *models.APIToken) {
	now := time.Now().UTC()
	if err := s.DB.Model(&models.APIToken{}).
		Where("id = ?", record.ID).
		UpdateColumn("last_used_at", now).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		// Intentionally silent: noisy logging here would be attacker-triggerable.
		_ = err
	}
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="nograph"`)
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error": "a valid API token is required",
	})
}
