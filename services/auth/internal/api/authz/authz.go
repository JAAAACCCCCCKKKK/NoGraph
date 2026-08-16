// Package authz authenticates API tokens and exposes the authenticated user to
// handlers. Every feature package with protected routes imports it, which is
// why it lives apart from the auth handlers that mint tokens: those handlers
// depend on this, not the other way round.
package authz

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/srv/auth"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// contextKey is unexported so no other package can collide with our context
// values or forge one.
type contextKey int

const principalContextKey contextKey = iota

// errUnauthenticated is the single failure returned for every rejection reason.
// Callers must not learn whether a token was unknown, revoked, or belonged to a
// deleted user — that distinction is an oracle for an attacker.
var errUnauthenticated = errors.New("unauthenticated")

// Principal is who is making a request: the account, the specific token that
// authenticated it, and what that token may do.
//
// Authorization hangs off the token rather than the user on purpose. Two tokens
// belonging to the same person can carry different powers, so a token pasted
// into a script need not be able to do everything its owner can.
type Principal struct {
	User  *models.User
	Token *models.APIToken

	// permissions is the token's granted set, resolved once per request. Empty
	// is the ordinary case and is not a lesser state: every token, with or
	// without entries here, may read its own account and manage its owner's
	// tokens. This set holds only the powers that reach further than that.
	permissions map[string]bool
}

// Can reports whether the token carries a named permission.
func (p *Principal) Can(name string) bool {
	if p == nil {
		return false
	}
	return p.permissions[name]
}

// PermissionNames returns the token's permissions in a stable order, for
// display and for tests.
func (p *Principal) PermissionNames() []string {
	if p == nil {
		return nil
	}
	names := make([]string, 0, len(p.permissions))
	for name := range p.permissions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RequireAuth builds middleware that rejects any request not carrying a live
// API token. Handlers behind it can rely on PrincipalFromContext succeeding.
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

			granted, err := TokenPermissions(r.Context(), db, record.ID)
			if err != nil {
				// Failing open here would silently promote a token to whatever
				// the route requires, so a permission lookup failure is a
				// rejection rather than an empty set.
				log.Printf("authz: loading token permissions: %v", err)
				WriteUnauthorized(w)
				return
			}

			touch(db, record)

			principal := &Principal{User: user, Token: record, permissions: granted}
			ctx := context.WithValue(r.Context(), principalContextKey, principal)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// TokenPermissions resolves the permission names granted to a token.
func TokenPermissions(ctx context.Context, db *gorm.DB, tokenID uuid.UUID) (map[string]bool, error) {
	var names []string
	err := db.WithContext(ctx).
		Model(&models.TokenPermission{}).
		Joins("JOIN permissions ON permissions.id = token_permissions.permission_id").
		Where("token_permissions.token_id = ?", tokenID).
		Pluck("permissions.name", &names).Error
	if err != nil {
		return nil, err
	}

	granted := make(map[string]bool, len(names))
	for _, name := range names {
		granted[name] = true
	}
	return granted, nil
}

// RequirePermission builds middleware that rejects a caller whose token lacks a
// named permission. It must be mounted inside a RequireAuth group; on its own it
// rejects everything, since without that middleware no principal is in context.
//
// This returns 403 rather than the opaque 401 used for authentication: the
// caller has already proven who they are, so concealing that the route exists
// would only confuse a legitimate operator without slowing anyone down.
func RequirePermission(name string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := PrincipalFromContext(r.Context())
			if !ok || !principal.Can(name) {
				httpx.WriteError(w, http.StatusForbidden,
					"this token does not carry the "+name+" permission")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// PrincipalFromContext returns the principal attached by RequireAuth.
func PrincipalFromContext(ctx context.Context) (*Principal, bool) {
	principal, ok := ctx.Value(principalContextKey).(*Principal)
	return principal, ok
}

// UserFromContext returns just the authenticated account, for the handlers that
// do not care which token was used.
func UserFromContext(ctx context.Context) (*models.User, bool) {
	principal, ok := PrincipalFromContext(ctx)
	if !ok {
		return nil, false
	}
	return principal.User, true
}

// TokenFromRequest reads the bearer token, and only from the Authorization
// header. There is deliberately no cookie fallback: tokens never expire and
// nothing logs a session out, so an HttpOnly session cookie would be a
// permanent credential that neither the page nor the user could clear. A token
// held explicitly by the client is one the client can stop sending.
func TokenFromRequest(r *http.Request) (string, error) {
	return auth.ParseBearer(r.Header.Get("Authorization"))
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

	if !record.IsUsable() {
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
	httpx.WriteError(w, http.StatusUnauthorized, "a valid API token is required, call 'GET /auth/{provider}/issue' via browser to mint one")
}
