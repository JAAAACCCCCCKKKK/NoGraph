package auth

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// recoveryCodeCount is how many codes an account is given, once, at
	// creation. They are single use and are never reissued, so this is the
	// total number of times an account can ever be recovered.
	recoveryCodeCount = 10

	// recoveryCodeSeparator joins the stored hashes. A colon cannot occur in
	// the hex hashes it separates, so splitting is unambiguous.
	recoveryCodeSeparator = ":"
)

// recoveryRoutes mounts account recovery. Both routes are public and take the
// code in the body, because the entire premise is a caller with no usable
// token — requiring one would defeat the feature.
//
// The two are split so that looking is not destructive: a caller has to see
// their tokens before choosing which to delete, and consuming a code just to
// read metadata would burn one per attempt.
func (h *Handler) recoveryRoutes(r chi.Router) {
	r.Route("/recovery", func(r chi.Router) {
		r.Post("/tokens", h.handleRecoveryListTokens)
		r.Post("/tokens/{tokenID}/delete", h.handleRecoveryDeleteToken)
	})
}

// newRecoveryCodes mints a set of codes, returning the plaintexts to hand to
// the user and the joined hashes to store.
func newRecoveryCodes() (plaintexts []string, stored string, err error) {
	hashes := make([]string, 0, recoveryCodeCount)
	plaintexts = make([]string, 0, recoveryCodeCount)

	for i := 0; i < recoveryCodeCount; i++ {
		code, err := srvauth.NewRecoveryCode()
		if err != nil {
			return nil, "", err
		}
		plaintexts = append(plaintexts, code.Plaintext)
		hashes = append(hashes, code.Hash)
	}

	return plaintexts, strings.Join(hashes, recoveryCodeSeparator), nil
}

// splitRecoveryHashes parses the stored column, dropping empties so that a
// blank column and a column of separators both yield nothing.
func splitRecoveryHashes(stored string) []string {
	var out []string
	for _, part := range strings.Split(stored, recoveryCodeSeparator) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// recoveryRequest is the body both recovery endpoints take.
type recoveryRequest struct {
	RecoveryCode string `json:"recovery_code"`
}

// readRecoveryCode decodes and shape-checks the body. Like handleExchange, the
// body is capped because these endpoints are unauthenticated.
func readRecoveryCode(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req recoveryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return "", false
	}

	// Reject anything not even shaped like a recovery code before querying, so
	// a malformed guess never costs a table scan.
	code := strings.TrimSpace(req.RecoveryCode)
	if !strings.HasPrefix(code, srvauth.RecoveryPrefix) {
		writeRecoveryRejected(w)
		return "", false
	}
	return code, true
}

// writeRecoveryRejected is the single opaque failure for every bad code, for
// the same reason RequireAuth has one: a caller must not learn whether a code
// was unknown, already used, or belonged to a different account.
func writeRecoveryRejected(w http.ResponseWriter) {
	httpx.WriteError(w, http.StatusUnauthorized, "invalid or already used recovery code")
}

// findUserByRecoveryCode resolves a plaintext code to its owner.
//
// The comparison is on the hash and is exact: string_to_array splits the stored
// column on the separator and the hash must equal one whole element. A LIKE
// over the column would match a hash that merely appeared inside another, and
// would have to escape the pattern.
func findUserByRecoveryCode(tx *gorm.DB, plaintext string) (*models.User, error) {
	var user models.User
	err := tx.Where("? = ANY(string_to_array(recovery_codes, ?))",
		srvauth.HashToken(plaintext), recoveryCodeSeparator).
		First(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// handleRecoveryListTokens shows an account's token metadata to the holder of a
// recovery code. It deliberately does not consume the code: the caller needs
// this list to choose what to delete, and charging a code per look would leave
// someone with ten codes and no way to use them.
//
// Only metadata is returned, and tokenSummary carries no secret, so a valid
// code reveals nothing a token's own owner should not see.
func (h *Handler) handleRecoveryListTokens(w http.ResponseWriter, r *http.Request) {
	code, ok := readRecoveryCode(w, r)
	if !ok {
		return
	}

	user, err := findUserByRecoveryCode(h.DB.WithContext(r.Context()), code)
	if err != nil {
		writeRecoveryRejected(w)
		return
	}

	var records []models.APIToken
	if err := h.DB.WithContext(r.Context()).
		Where("user_id = ?", user.ID).
		Order("created_at DESC").
		Find(&records).Error; err != nil {
		log.Printf("recovery: listing tokens: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list tokens")
		return
	}

	ids := make([]uuid.UUID, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	granted, err := permissionsByToken(h.DB.WithContext(r.Context()), ids)
	if err != nil {
		log.Printf("recovery: loading permissions: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list tokens")
		return
	}

	summaries := make([]tokenSummary, 0, len(records))
	for _, record := range records {
		summaries = append(summaries, summarize(record, granted[record.ID]))
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"tokens":                summaries,
		"max_tokens":            user.MaxTokens,
		"recovery_codes_left":   len(splitRecoveryHashes(user.RecoveryCodes)),
		"deleting_one_frees_up": "Deleting an unrevoked token frees a quota slot so a new token can be issued.",
	})
}

// handleRecoveryDeleteToken deletes one unrevoked token and consumes the code.
//
// Revoked tokens are deliberately out of reach, exactly as they are for the
// owner's own DELETE. Letting a recovery code clear a tombstone would hand back
// the quota slot a revocation took away, turning every ban into an
// inconvenience — and recovery codes are held by the very people a ban targets.
//
// Suspended tokens stay deletable here, matching handleDeleteToken: suspension
// withdraws what a token may do, not its owner's ability to clean up.
//
// The lookup, the delete, and the consumption share one transaction with the
// user row locked, so two concurrent uses of the same code cannot both delete a
// token, and a code cannot be spent without something being deleted.
func (h *Handler) handleRecoveryDeleteToken(w http.ResponseWriter, r *http.Request) {
	code, ok := readRecoveryCode(w, r)
	if !ok {
		return
	}

	tokenID, err := uuid.Parse(chi.URLParam(r, "tokenID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid token id")
		return
	}

	var remaining int
	// Captured inside the transaction so the cache can be told about the row
	// after it commits; see below.
	var deleted models.APIToken
	err = h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		user, err := findUserByRecoveryCode(tx, code)
		if err != nil {
			return err
		}

		// Re-read under a lock so the code is still unused at the moment it is
		// spent. Without this, two requests can both read the same code as
		// present and both delete a token.
		var locked models.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&locked, "id = ?", user.ID).Error; err != nil {
			return err
		}

		hashes := splitRecoveryHashes(locked.RecoveryCodes)
		kept := make([]string, 0, len(hashes))
		used := false
		for _, hash := range hashes {
			if hash == srvauth.HashToken(code) {
				used = true
				continue
			}
			kept = append(kept, hash)
		}
		if !used {
			return gorm.ErrRecordNotFound
		}

		// Returning captures the deleted row's token_hash in this same query,
		// so the cache write below costs no extra round trip.
		res := tx.Clauses(clause.Returning{}).
			Where("id = ? AND user_id = ? AND revoked_at IS NULL", tokenID, locked.ID).
			Delete(&deleted)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			// Nothing was deleted, so the code is not spent: rolling back is
			// what keeps a wrong token id from costing the caller a code.
			return errRecoveryTargetNotFound
		}
		// In this transaction, like the code being spent: the deletion and
		// its announcement happen together or not at all.
		if err := h.Events.Record(tx, events.TokenDeleted, tokenID); err != nil {
			return err
		}

		remaining = len(kept)
		return tx.Model(&locked).
			UpdateColumn("recovery_codes", strings.Join(kept, recoveryCodeSeparator)).Error
	})

	switch {
	case err == nil:
	case isRecoveryTargetNotFound(err):
		httpx.WriteError(w, http.StatusNotFound, "token not found, already revoked, or not yours")
		return
	default:
		writeRecoveryRejected(w)
		return
	}

	// The same eviction handleDeleteToken does, and for the same reason: this
	// route destroys a row, so a cached entry describing it has to go now
	// rather than at the end of its TTL, or the deleted credential keeps
	// authenticating. Deliberately after the transaction commits - evicting
	// for a delete that then rolled back would be a lie in the other
	// direction.
	h.AuthCache.Delete(r.Context(), deleted.TokenHash)
	h.Events.Wake()

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"message":             "Token deleted. A quota slot is now free; request a new token from the provider.",
		"recovery_codes_left": remaining,
	})
}

// errRecoveryTargetNotFound distinguishes "the code was fine, the token was
// not" from "the code was bad", so the former can roll back without spending a
// code and still report something a caller can act on.
var errRecoveryTargetNotFound = &recoveryTargetError{}

type recoveryTargetError struct{}

func (e *recoveryTargetError) Error() string { return "recovery target token not found" }

func isRecoveryTargetNotFound(err error) bool {
	_, ok := err.(*recoveryTargetError)
	return ok
}

// clearHandoffRecoveryCodes blanks the plaintext codes carried across a
// handoff, called as soon as the exchange has read them.
func (h *Handler) clearHandoffRecoveryCodes(ctx context.Context, handoffID uuid.UUID) {
	if err := h.DB.WithContext(ctx).
		Model(&models.AuthHandoff{}).
		Where("id = ?", handoffID).
		UpdateColumn("recovery_codes", "").Error; err != nil {
		// Not fatal to the request: the row expires shortly anyway, and failing
		// the exchange here would cost the user the token they just earned.
		log.Printf("recovery: clearing handoff codes: %v", err)
	}
}
