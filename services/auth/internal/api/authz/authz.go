// Package authz authenticates API tokens and exposes the authenticated user to
// handlers. Every feature package with protected routes imports it, which is
// why it lives apart from the auth handlers that mint tokens: those handlers
// depend on this, not the other way round.
package authz

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/srv/auth"
	"gorm.io/gorm"
)

// SessionCookie holds the API token so a browser stays authenticated without
// the user handling the token by hand.
const SessionCookie = "nograph_session"

// contextKey is unexported so no other package can collide with our context
// values or forge one.
type contextKey int

const userContextKey contextKey = iota

// errUnauthenticated is the single failure returned for every rejection reason.
// Callers must not learn whether a token was unknown, revoked, expired, or
// belonged to a deleted user — that distinction is an oracle for an attacker.
var errUnauthenticated = errors.New("unauthenticated")

// RequireAuth builds middleware that rejects any request not carrying a live
// API token. Handlers behind it can rely on UserFromContext returning a user.
func RequireAuth(db *gorm.DB) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := TokenFromRequest(r)
			if err != nil {
				WriteUnauthorized(w)
				return
			}

			user, record, err := authenticate(r.Context(), db, token)
			if err != nil {
				WriteUnauthorized(w)
				return
			}

			touch(db, record)

			ctx := context.WithValue(r.Context(), userContextKey, user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// UserFromContext returns the authenticated user attached by RequireAuth.
func UserFromContext(ctx context.Context) (*models.User, bool) {
	user, ok := ctx.Value(userContextKey).(*models.User)
	return user, ok
}

// TokenFromRequest prefers the Authorization header, which is what curl,
// Postman, and apifox send, and falls back to the session cookie so a browser
// that completed the OAuth flow stays authenticated without scripting.
func TokenFromRequest(r *http.Request) (string, error) {
	if header := r.Header.Get("Authorization"); header != "" {
		return auth.ParseBearer(header)
	}

	cookie, err := r.Cookie(SessionCookie)
	if err != nil || cookie.Value == "" {
		return "", auth.ErrMalformedToken
	}
	return cookie.Value, nil
}

// authenticate resolves a plaintext token to its owner.
//
// Identity comes from the token alone: the presented secret is hashed, the hash
// is looked up, and the row names the user. Nothing client-supplied — an email,
// a user ID, a username — is consulted or trusted, because the token already
// proves everything such a field could claim.
func authenticate(ctx context.Context, db *gorm.DB, plaintext string) (*models.User, *models.APIToken, error) {
	var record models.APIToken
	err := db.WithContext(ctx).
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
	if err := db.WithContext(ctx).First(&user, "id = ?", record.UserID).Error; err != nil {
		return nil, nil, errUnauthenticated
	}

	return &user, &record, nil
}

// touch records last use. It is best-effort: a failed bookkeeping write must
// never reject an otherwise valid request, and it deliberately runs outside the
// request context so a client disconnect does not cancel it.
func touch(db *gorm.DB, record *models.APIToken) {
	if err := db.Model(&models.APIToken{}).
		Where("id = ?", record.ID).
		UpdateColumn("last_used_at", time.Now().UTC()).Error; err != nil &&
		!errors.Is(err, gorm.ErrRecordNotFound) {
		// Intentionally silent: noisy logging here would be attacker-triggerable.
		_ = err
	}
}

// WriteUnauthorized emits the single, opaque 401 used for every rejection.
func WriteUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="nograph"`)
	httpx.WriteError(w, http.StatusUnauthorized, "a valid API token is required")
}
