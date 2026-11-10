package auth

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/events/v1"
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

		// Also the caller's own tokens, but a power rather than housekeeping:
		// seeing your situation and freeing your own quota stay available
		// under a suspension, editing does not. See authz.RequireUsable.
		r.Group(func(r chi.Router) {
			r.Use(authz.RequireUsable())
			r.Post("/{tokenID}/rename", h.handleRenameToken)
		})
		r.Group(func(r chi.Router) {
			r.Use(authz.RequireUsable())
			r.Post("/{tokenID}/rename", h.handleRenameToken)
		})
		// Moderation. RequirePermission is layered on top of the RequireAuth
		// this sub-router already sits behind.
		//
		// The budget here is stricter than the global one and keyed per
		// moderator. Burst has to clear a whole ban sweep in one go, though:
		// banning a user means revoking every token they hold, up to their
		// max_tokens, so a burst of 1 would make the documented procedure
		// impossible to carry out without sleeping between calls.
		r.Group(func(r chi.Router) {
			r.Use(authz.RequirePermission(models.PermTokensRevoke))
			// A suspended token keeps its permissions but not the right to
			// exercise them: moderating other people is exactly the kind of
			// reach RequireUsable exists to withdraw. Listing and deleting,
			// above, stay open to a suspended caller on purpose.
			r.Use(authz.RequireUsable())
			r.Use(ratelimit.Limit(ratelimit.Config{RequestsPerSecond: 1, Burst: 10, Redis: h.Redis}))
			r.Post("/{tokenID}/revoke", h.handleRevokeToken)
			r.Post("/{tokenID}/suspend", h.handleSuspendToken)
			r.Post("/{tokenID}/unsuspend", h.handleUnsuspendToken)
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
	Suspended   bool       `json:"suspended"`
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
		Suspended:   record.Suspended,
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
// A *suspended* token, by contrast, is still deletable, and this route is
// deliberately not behind authz.RequireUsable. Suspension withdraws what a
// token may do to the world, not a user's ability to tidy up their own
// account, and revocation remains the tool for a hold nobody can shrug off.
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
	changed, err := h.changeToken(r.Context(), events.TokenDeleted, tokenID, func(tx *gorm.DB) *gorm.DB {
		return tx.
			Clauses(clause.Returning{}).
			Where("id = ? AND user_id = ? AND revoked_at IS NULL", tokenID, user.ID).
			Delete(&deleted)
	})
	if err != nil {
		log.Printf("tokens: deleting: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not delete token")
		return
	}
	if !changed {
		httpx.WriteError(w, http.StatusNotFound, "token not found")
		return
	}

	// Deletion is permanent, so the cache must stop trusting this hash right
	// away rather than waiting out its TTL. Delete rather than Invalidate:
	// the row is gone, not merely dead, and /auth/verify answers those two
	// with different status codes - see authcache.Delete.
	h.AuthCache.Delete(r.Context(), deleted.TokenHash)
	h.Events.Wake()

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token deleted"})
}

// changeToken applies a change that takes a token away - a suspension, a
// revocation or a deletion - and records the event announcing it, as one
// transaction. It reports whether the change matched a token.
//
// One transaction is the point. The event is how forum and chat learn to drop
// the token's open sockets at once (see internal/events), and it has to exist
// exactly when the change does: committed separately, a failure between the
// two would leave either a dead token nobody was told about or an
// announcement of something that never happened. When nothing matched,
// nothing is recorded.
//
// Callers still update the auth cache themselves, after this returns: the
// cache must only ever follow a commit, and each kind of change writes it
// differently.
func (h *Handler) changeToken(
	ctx context.Context, kind eventsv1.TokenEventType, tokenID uuid.UUID, change func(tx *gorm.DB) *gorm.DB,
) (bool, error) {
	changed := false
	err := h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := change(tx)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return nil
		}
		changed = true
		return h.Events.Record(tx, kind, tokenID)
	})
	return changed && err == nil, err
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
	changed, err := h.changeToken(r.Context(), events.TokenRevoked, tokenID, func(tx *gorm.DB) *gorm.DB {
		return tx.
			Clauses(clause.Returning{}).
			Model(&revoked).
			Where("id = ? AND revoked_at IS NULL", tokenID).
			UpdateColumns(map[string]any{
				// Both columns in one statement. Chaining two UpdateColumn
				// calls would issue two UPDATEs, and the second would match
				// nothing - its WHERE still demands revoked_at IS NULL, which
				// the first has just falsified - leaving RowsAffected at 0
				// and reporting a successful revocation as a 404.
				"revoked_at": time.Now().UTC(),
				"suspended":  true,
			})
	})
	if err != nil {
		log.Printf("tokens: revoking: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not revoke token")
		return
	}
	if !changed {
		httpx.WriteError(w, http.StatusNotFound, "token not found or already revoked")
		return
	}

	// The revocation list: flip the cached entry's valid flag to FALSE right
	// away, so a token that was cached as live before this call stops
	// authenticating on its very next use instead of surviving until the
	// cache's TTL lapses - see authcache.Invalidate.
	h.AuthCache.Invalidate(r.Context(), revoked.TokenHash)
	h.Events.Wake()

	// The only record of who moderated what. Worth having when a ban is
	// questioned later, and it names the acting token as well as the account,
	// since the two carry different powers.
	log.Printf("tokens: token %s revoked by user %s using token %s",
		tokenID, actor.User.ID, actor.Token.ID)

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token revoked"})
}

// handleSuspendToken suspends any user's token. Requires tokens.revoke.
//
// Suspension is revocation's reversible sibling, and a narrower one. The
// token keeps authenticating: its owner can still read their account, list
// their tokens and delete them. What it loses is everything behind
// authz.RequireUsable, which is the reach that makes a token worth
// moderating. handleUnsuspendToken gives it back, so this is the right tool
// for a moderator who wants to stop a token now and decide later.
//
// It shares revocation's immunity rule - tokens.immune protects a token from
// both - since otherwise suspension would be a way around it.
func (h *Handler) handleSuspendToken(w http.ResponseWriter, r *http.Request) {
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
		httpx.WriteError(w, http.StatusInternalServerError, "could not suspend token")
		return
	}
	if immune {
		httpx.WriteError(w, http.StatusForbidden,
			"this token carries "+models.PermTokensImmune+" and cannot be suspended")
		return
	}

	var suspended models.APIToken
	changed, err := h.changeToken(r.Context(), events.TokenSuspended, tokenID, func(tx *gorm.DB) *gorm.DB {
		return tx.
			Clauses(clause.Returning{}).
			Model(&suspended).
			Where("id = ? AND suspended = FALSE AND revoked_at IS NULL", tokenID).
			UpdateColumn("suspended", true)
	})
	if err != nil {
		log.Printf("tokens: suspending: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not suspend token")
		return
	}
	if !changed {
		httpx.WriteError(w, http.StatusNotFound, "token not found, already suspended, or revoked")
		return
	}

	// Suspend, not Invalidate: the token must go on authenticating and only
	// lose its powers, so this flips the cached entry's usable flag rather
	// than its valid flag - see authcache.Suspend.
	h.AuthCache.Suspend(r.Context(), suspended.TokenHash)
	h.Events.Wake()

	log.Printf("tokens: token %s suspended by user %s using token %s",
		tokenID, actor.User.ID, actor.Token.ID)

	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token suspended"})
}

// handleUnsuspendToken lifts a suspension. Requires tokens.revoke.
//
// A revoked token is deliberately out of reach here. Revocation also sets
// suspended, so without the revoked_at guard below this route would clear a
// moderation tombstone's suspension flag and answer "Token unsuspended" for
// a credential that is still permanently dead - undoing half of a ban and
// misreporting the other half. Revocation stays one-way, as documented on
// handleRevokeToken.
//
// There is no immunity check: tokens.immune protects a token from being
// taken away, and this only gives one back.
func (h *Handler) handleUnsuspendToken(w http.ResponseWriter, r *http.Request) {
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

	var unsuspended models.APIToken
	res := h.DB.WithContext(r.Context()).
		Clauses(clause.Returning{}).
		Model(&unsuspended).
		Where("id = ? AND suspended = TRUE AND revoked_at IS NULL", tokenID).
		UpdateColumn("suspended", false)
	if res.Error != nil {
		log.Printf("tokens: unsuspending: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not unsuspend token")
		return
	}
	if res.RowsAffected != 1 {
		httpx.WriteError(w, http.StatusNotFound, "token not found, not suspended, or revoked")
		return
	}

	// Forget, not Suspend's inverse: the suspend that preceded this left a
	// sticky usable:false member that Set refuses to overwrite, so anything
	// short of dropping the entry would keep the token powerless for a
	// further TTL - see authcache.Forget.
	h.AuthCache.Forget(r.Context(), unsuspended.TokenHash)

	log.Printf("tokens: token %s unsuspended by user %s using token %s",
		tokenID, actor.User.ID, actor.Token.ID)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"message": "Token unsuspended"})
}

// TokenRenameRequest is the request body for renaming a token.
// NewName is the new name for the token. It must be non-empty and at most maxTokenNameLen characters long.
type TokenRenameRequest struct {
	NewName string `json:"new_name"`
}

// handleRenameToken renames one of the caller's own tokens.
//
// The name is a display label and nothing else — no permission, quota or
// liveness decision reads it — so this is the one token route that changes a
// row without touching the auth cache: nothing cached can go stale.
//
// Ownership is the whole authorization story, and it lives in the WHERE
// clause rather than in a row loaded and compared afterwards, exactly as in
// handleDeleteToken. There is no cross-user form of this and no permission
// that unlocks one; renaming somebody else's token is not a refused operation
// but an absent one.
//
// A revoked or suspended token cannot be renamed. Editing is a power, not
// housekeeping — the route sits behind authz.RequireUsable for the caller's
// own token, and this WHERE clause is the same rule applied to the target.
//
// Every miss is the same 404: not found, not yours, or not in a renamable
// state are deliberately indistinguishable. A 403 would confirm the ID exists
// and let a caller enumerate other users' tokens, which is the reasoning
// handleDeleteToken already documents.
func (h *Handler) handleRenameToken(w http.ResponseWriter, r *http.Request) {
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
	var req TokenRenameRequest
	var target models.APIToken

	// Capped like every other body this service decodes.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Trimmed before validating, so a name of pure whitespace is rejected
	// rather than stored as a blank label its owner cannot tell apart. Unlike
	// the issue flow there is no fallback to defaultTokenName: an explicit
	// rename to nothing is a mistake worth reporting, not a default to apply.
	name := strings.TrimSpace(req.NewName)
	if name == "" {
		httpx.WriteError(w, http.StatusBadRequest, "new_name is required")
		return
	}
	if len(name) > maxTokenNameLen {
		httpx.WriteError(w, http.StatusBadRequest, "name is too long")
		return
	}

	res := h.DB.WithContext(r.Context()).
		Clauses(clause.Returning{}).
		Model(&target).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL AND suspended = FALSE",
			tokenID, actor.User.ID).
		UpdateColumn("name", name)
	if res.Error != nil {
		log.Printf("tokens: renaming: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not rename token")
		return
	}
	if res.RowsAffected != 1 {
		httpx.WriteError(w, http.StatusNotFound, "token not found")
		return
	}

	// Echo the stored name back: it is the trimmed form, which is not
	// necessarily what the caller sent.
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"message":  "Token renamed",
		"token_id": target.ID.String(),
		"name":     target.Name,
	})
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
