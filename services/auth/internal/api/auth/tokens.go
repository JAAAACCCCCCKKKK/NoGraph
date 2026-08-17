package auth

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// maxTokenNameLen matches the api_tokens.name column width.
	maxTokenNameLen = 255

	defaultTokenName = "API token"
)

// tokenRoutes mounts token management. There is deliberately no create route:
// tokens come only from /auth/{provider}/issue, so an existing token cannot be
// used to bootstrap more of itself.
//
// Listing and deleting are general powers: every token has them over its own
// owner's tokens, with no permission required. Revoking reaches other people's
// tokens, so it is the one route gated on a permission.
func (h *Handler) tokenRoutes(r chi.Router) {
	r.Route("/tokens", func(r chi.Router) {
		r.Get("/", h.handleListTokens)
		r.Delete("/{tokenID}", h.handleDeleteToken)

		// Moderation. RequirePermission is layered on top of the RequireAuth
		// this sub-router already sits behind.
		r.Group(func(r chi.Router) {
			r.Use(authz.RequirePermission(models.PermTokensRevoke))
			r.Post("/{tokenID}/revoke", h.handleRevokeToken)
		})
	})
}

// tokenSummary is a token's non-secret metadata. It is a distinct type from
// models.APIToken so that adding a column can never silently start serializing
// a secret, even if someone removes the json:"-" tag on TokenHash.
type tokenSummary struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	Prefix      string     `json:"prefix"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
	Permissions []string   `json:"permissions"`
}

func summarize(record models.APIToken, permissions []string) tokenSummary {
	if permissions == nil {
		permissions = []string{}
	}
	return tokenSummary{
		ID:          record.ID,
		Name:        record.Name,
		Prefix:      record.Prefix,
		CreatedAt:   record.CreatedAt,
		LastUsedAt:  record.LastUsedAt,
		RevokedAt:   record.RevokedAt,
		Permissions: permissions,
	}
}

// permissionsByToken loads the permission names for a set of tokens in one
// query, so listing N tokens does not cost N+1 round trips.
func permissionsByToken(tx *gorm.DB, tokenIDs []uuid.UUID) (map[uuid.UUID][]string, error) {
	byToken := make(map[uuid.UUID][]string, len(tokenIDs))
	if len(tokenIDs) == 0 {
		return byToken, nil
	}

	var rows []struct {
		TokenID uuid.UUID
		Name    string
	}
	err := tx.Model(&models.TokenPermission{}).
		Select("token_permissions.token_id, permissions.name").
		Joins("JOIN permissions ON permissions.id = token_permissions.permission_id").
		Where("token_permissions.token_id IN ?", tokenIDs).
		Order("permissions.name").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	for _, row := range rows {
		byToken[row.TokenID] = append(byToken[row.TokenID], row.Name)
	}
	return byToken, nil
}

// handleListTokens returns the caller's own tokens, newest first.
//
// Revoked tokens are included, and must be: they still consume quota, so
// omitting them would leave a user unable to mint a token with no visible
// reason why.
func (h *Handler) handleListTokens(w http.ResponseWriter, r *http.Request) {
	user, ok := authz.UserFromContext(r.Context())
	if !ok {
		authz.WriteUnauthorized(w)
		return
	}

	var records []models.APIToken
	// user_id is the authorization boundary, applied in the query rather than
	// filtered afterwards. There is no code path that reads another user's row.
	if err := h.DB.WithContext(r.Context()).
		Where("user_id = ?", user.ID).
		Order("created_at DESC").
		Find(&records).Error; err != nil {
		log.Printf("tokens: listing: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list tokens")
		return
	}

	ids := make([]uuid.UUID, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	granted, err := permissionsByToken(h.DB.WithContext(r.Context()), ids)
	if err != nil {
		log.Printf("tokens: loading permissions: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list tokens")
		return
	}

	// Non-nil slice so an empty list serializes as [] rather than null.
	summaries := make([]tokenSummary, 0, len(records))
	for _, record := range records {
		summaries = append(summaries, summarize(record, granted[record.ID]))
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"tokens":     summaries,
		"max_tokens": user.MaxTokens,
	})
}

// handleDeleteToken destroys one of the caller's own tokens, freeing its quota.
//
// This is a hard DELETE, not a revocation: a user reclaiming a slot they are
// finished with should not leave a permanent record behind, and the row holds
// nothing worth auditing once its owner is done with it.
//
// A revoked token cannot be deleted. That asymmetry is the point — revocation
// is a moderator's act, and letting the moderated party erase the tombstone
// would hand back the quota slot and undo the ban. The WHERE clause enforces
// both that and ownership; nothing is loaded and compared afterwards.
//
// Deleting someone else's token, or one already revoked, returns the same 404.
// A 403 would confirm the ID exists, letting a caller enumerate other users'
// tokens and learn which have been moderated.
func (h *Handler) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	user, ok := authz.UserFromContext(r.Context())
	if !ok {
		authz.WriteUnauthorized(w)
		return
	}

	tokenID, err := uuid.Parse(chi.URLParam(r, "tokenID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid token id")
		return
	}

	// Returning captures the deleted row's token_hash in this same query, so
	// invalidating its cache entry (see below) costs no extra round trip.
	var deleted models.APIToken
	res := h.DB.WithContext(r.Context()).
		Clauses(clause.Returning{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL", tokenID, user.ID).
		Delete(&deleted)
	if res.Error != nil {
		log.Printf("tokens: deleting: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not delete token")
		return
	}
	if res.RowsAffected != 1 {
		httpx.WriteError(w, http.StatusNotFound, "token not found")
		return
	}

	// Deletion is permanent, so the cache must stop trusting this hash right
	// away rather than waiting out its TTL - see authcache.Invalidate.
	h.AuthCache.Invalidate(r.Context(), deleted.TokenHash)

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token deleted"})
}

// handleRevokeToken revokes any user's token. Requires tokens.revoke.
//
// Revocation is not deletion and is not reversible from inside the service. The
// row stays, keeps consuming its owner's quota, and cannot be deleted by them,
// so revoking every token a user has is a durable ban rather than a speed bump.
// Undoing one means editing the database directly, which is the intended level
// of friction for reversing a moderation decision.
//
// Unlike every other token route, this one is deliberately not scoped by
// user_id: acting on other people's tokens is the entire purpose.
//
// A target holding tokens.immune is refused. That permission is checked on the
// target, never on the caller, and there is no override — no permission pierces
// it, by design. The consequence is worth stating plainly: an immune token that
// leaks cannot be killed through the API by anyone but its owner, and clearing
// it otherwise means a DELETE against token_permissions in the database.
func (h *Handler) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	actor, ok := authz.PrincipalFromContext(r.Context())
	if !ok {
		authz.WriteUnauthorized(w)
		return
	}

	tokenID, err := uuid.Parse(chi.URLParam(r, "tokenID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid token id")
		return
	}

	immune, err := h.tokenIsImmune(r.Context(), tokenID)
	if err != nil {
		log.Printf("tokens: checking immunity: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not revoke token")
		return
	}
	if immune {
		// 403 rather than 404: the caller already holds tokens.revoke, so they
		// are an operator who needs to know why this failed. Telling them
		// reveals nothing they could not learn by trying.
		httpx.WriteError(w, http.StatusForbidden,
			"this token carries "+models.PermTokensImmune+" and cannot be revoked")
		return
	}

	// Returning captures the revoked row's token_hash in this same query, so
	// invalidating its cache entry (see below) costs no extra round trip.
	var revoked models.APIToken
	res := h.DB.WithContext(r.Context()).
		Clauses(clause.Returning{}).
		Model(&revoked).
		Where("id = ? AND revoked_at IS NULL", tokenID).
		UpdateColumn("revoked_at", time.Now().UTC())
	if res.Error != nil {
		log.Printf("tokens: revoking: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not revoke token")
		return
	}
	if res.RowsAffected != 1 {
		httpx.WriteError(w, http.StatusNotFound, "token not found or already revoked")
		return
	}

	// The revocation list: flip the cached entry's valid flag to FALSE right
	// away, so a token that was cached as live before this call stops
	// authenticating on its very next use instead of surviving until the
	// cache's TTL lapses - see authcache.Invalidate.
	h.AuthCache.Invalidate(r.Context(), revoked.TokenHash)

	// The only record of who moderated what. Worth having when a ban is
	// questioned later, and it names the acting token as well as the account,
	// since the two carry different powers.
	log.Printf("tokens: token %s revoked by user %s using token %s",
		tokenID, actor.User.ID, actor.Token.ID)

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token revoked"})
}

// tokenIsImmune reports whether a token is protected from external revocation.
func (h *Handler) tokenIsImmune(ctx context.Context, tokenID uuid.UUID) (bool, error) {
	var count int64
	err := h.DB.WithContext(ctx).
		Model(&models.TokenPermission{}).
		Joins("JOIN permissions ON permissions.id = token_permissions.permission_id").
		Where("token_permissions.token_id = ? AND permissions.name = ?",
			tokenID, models.PermTokensImmune).
		Count(&count).Error
	return count > 0, err
}
