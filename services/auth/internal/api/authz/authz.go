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

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authcache"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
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

	// usable mirrors APIToken.IsUsable: false once the token is suspended (or
	// revoked, though a revoked one never gets this far). It is what
	// RequireUsable consults, and is deliberately separate from permissions —
	// suspension takes powers away from a token that was entitled to them,
	// rather than being one more power it was never granted.
	usable bool
}

// Can reports whether the token carries a named permission.
func (p *Principal) Can(name string) bool {
	if p == nil {
		return false
	}
	return p.permissions[name]
}

// IsUsable reports whether the token may exercise its full powers, or is
// held by a suspension. See RequireUsable.
func (p *Principal) IsUsable() bool {
	if p == nil {
		return false
	}
	return p.usable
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
//
// cache, if non-nil, is consulted before the database on every request and
// repopulated after a database lookup succeeds - see package authcache. A nil
// cache (or one built with a nil Redis client) is a valid, always-miss cache,
// so every request simply falls back to the database as it did before
// caching existed.
func RequireAuth(db *gorm.DB, cache *authcache.Cache) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := TokenFromRequest(r)
			if err != nil {
				WriteUnauthorized(w)
				return
			}
			hash := auth.HashToken(token)

			user, tokenID, granted, usable, err := resolvePrincipalFields(r.Context(), db, cache, hash)
			if err != nil {
				WriteUnauthorized(w)
				return
			}

			Touch(db, hash)

			principal := &Principal{User: user, Token: &models.APIToken{ID: tokenID}, permissions: granted, usable: usable}
			ctx := context.WithValue(r.Context(), principalContextKey, principal)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// resolvePrincipalFields resolves a token hash to the fields RequireAuth
// needs to build a Principal, trying cache first.
//
// A cache hit still costs one database read - the user row, by primary key -
// because User carries fields (MaxTokens, CreatedAt) that can change after a
// token is minted, and caching them would either go stale or need its own
// invalidation path for every place that writes them. What the cache buys is
// skipping the token-by-hash lookup and the token_permissions join, which
// cannot change for a token's lifetime once minted (see TokenPermission) and
// so are safe to trust for the cache's TTL. A cache hit reporting the token
// invalid skips the database entirely, in both directions: no read is needed
// to reject it.
func resolvePrincipalFields(ctx context.Context, db *gorm.DB, cache *authcache.Cache, hash string) (*models.User, uuid.UUID, map[string]bool, bool, error) {
	if entry, ok := cache.Get(ctx, hash); ok {
		if !entry.Valid {
			return nil, uuid.Nil, nil, false, errUnauthenticated
		}
		var user models.User
		if err := db.WithContext(ctx).First(&user, "id = ?", entry.UserID).Error; err != nil {
			return nil, uuid.Nil, nil, false, errUnauthenticated
		}
		return &user, entry.TokenID, entry.Permissions, entry.Usable, nil
	}

	user, record, err := authenticate(ctx, db, hash)
	if err != nil {
		return nil, uuid.Nil, nil, false, err
	}

	granted, err := TokenPermissions(ctx, db, record.ID)
	if err != nil {
		// Failing open here would silently promote a token to whatever the
		// route requires, so a permission lookup failure is a rejection
		// rather than an empty set.
		log.Printf("authz: loading token permissions: %v", err)
		return nil, uuid.Nil, nil, false, errUnauthenticated
	}

	cache.Set(ctx, hash, authcache.Entry{
		TokenID:     record.ID,
		UserID:      record.UserID,
		Permissions: granted,
		Valid:       true,
		Usable:      record.IsUsable(),
	})

	return user, record.ID, granted, record.IsUsable(), nil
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

// RequireUsable builds middleware that refuses a suspended caller. Mount it on
// any route that is more than reading or tidying up one's own account —
// anything that reaches other users, exports data, or acts on the world
// outside this service. Listing and deleting one's own tokens deliberately
// stay outside it, so a suspended user can still see their situation and free
// their own quota.
//
// It must be mounted inside a RequireAuth group; on its own it rejects
// everything, since without that middleware no principal is in context.
//
// Like RequirePermission this is a 403, not the opaque 401: the caller has
// already authenticated, and a suspension they cannot see is one they cannot
// appeal.
func RequireUsable() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := PrincipalFromContext(r.Context())
			if !ok || !principal.IsUsable() {
				httpx.WriteError(w, http.StatusForbidden,
					"this token is suspended and may not be used for this")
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

// authenticate resolves a token's hash to its owner.
//
// Identity comes from the token alone: the hash is looked up and the row
// names the user. Nothing client-supplied — an email, a user ID, a username —
// is consulted or trusted, because the token already proves everything such a
// field could claim.
func authenticate(ctx context.Context, db *gorm.DB, hash string) (*models.User, *models.APIToken, error) {
	var record models.APIToken
	err := db.WithContext(ctx).
		Where("token_hash = ?", hash).
		First(&record).Error
	if err != nil {
		return nil, nil, errUnauthenticated
	}

	// Revocation is the only thing that stops a token authenticating.
	// Suspension is enforced further in, by RequireUsable, so a suspended
	// caller still reaches the routes that let them see and repair their own
	// account. See APIToken.IsMutable.
	if !record.IsMutable() {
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

// Touch records last use, keyed by hash rather than the token's row ID so it
// works identically whether this request's identity came from the database
// or from cache. It is best-effort: a failed bookkeeping write must never
// reject an otherwise valid request, and it deliberately runs outside the
// request context so a client disconnect does not cancel it.
func Touch(db *gorm.DB, hash string) {
	if err := db.Model(&models.APIToken{}).
		Where("token_hash = ?", hash).
		UpdateColumn("last_used_at", time.Now().UTC()).Error; err != nil &&
		!errors.Is(err, gorm.ErrRecordNotFound) {
		// Intentionally silent: noisy logging here would be attacker-triggerable.
		_ = err
	}
}

// WriteUnauthorized emits the single, opaque 401 used for every rejection.
func WriteUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="nograph-auth"`)
	httpx.WriteError(w, http.StatusUnauthorized, "a valid API token is required, call 'GET /auth/{provider}/issue' via browser to mint one")
}
