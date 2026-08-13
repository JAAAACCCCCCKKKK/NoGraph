package api

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	// maxTokenNameLen matches the api_tokens.name column width.
	maxTokenNameLen = 255

	defaultTokenName = "API token"

	// maxTokenTTLSeconds caps an explicitly requested lifetime at one year.
	// Unbounded lifetimes turn a leaked token into a permanent one.
	maxTokenTTLSeconds = 365 * 24 * 60 * 60
)

// tokenRoutes mounts token management. Every route here sits behind
// RequireAuth, so a user's *first* token must come from the OAuth login flow —
// these endpoints let them mint further ones for curl, Postman, or apifox.
func (s *Server) tokenRoutes(r chi.Router) {
	r.Route("/tokens", func(r chi.Router) {
		r.Get("/", s.handleListTokens)
		r.Post("/", s.handleCreateToken)
		r.Delete("/{tokenID}", s.handleRevokeToken)
	})
}

// tokenSummary is a token's non-secret metadata. It is a distinct type from
// models.APIToken so that adding a column can never silently start serializing
// a secret, even if someone removes the json:"-" tag on TokenHash.
type tokenSummary struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

func summarize(record models.APIToken) tokenSummary {
	return tokenSummary{
		ID:         record.ID,
		Name:       record.Name,
		Prefix:     record.Prefix,
		CreatedAt:  record.CreatedAt,
		LastUsedAt: record.LastUsedAt,
		ExpiresAt:  record.ExpiresAt,
		RevokedAt:  record.RevokedAt,
	}
}

// handleListTokens returns the caller's own tokens, newest first.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeUnauthorized(w)
		return
	}

	var records []models.APIToken
	// user_id is the authorization boundary, applied in the query rather than
	// filtered afterwards. There is no code path that reads another user's row.
	if err := s.DB.WithContext(r.Context()).
		Where("user_id = ?", user.ID).
		Order("created_at DESC").
		Find(&records).Error; err != nil {
		log.Printf("tokens: listing: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list tokens"})
		return
	}

	// Non-nil slice so an empty list serializes as [] rather than null.
	summaries := make([]tokenSummary, 0, len(records))
	for _, record := range records {
		summaries = append(summaries, summarize(record))
	}

	writeJSON(w, http.StatusOK, map[string]any{"tokens": summaries})
}

type createTokenRequest struct {
	Name string `json:"name"`

	// ExpiresInSeconds is a pointer so an omitted field is distinguishable
	// from an explicit zero.
	ExpiresInSeconds *int `json:"expires_in_seconds"`
}

// handleCreateToken mints a named token and returns its plaintext once.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeUnauthorized(w)
		return
	}

	var req createTokenRequest
	// An empty body is fine: everything has a default.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && err.Error() != "EOF" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = defaultTokenName
	}
	if len(name) > maxTokenNameLen {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "name is too long",
		})
		return
	}

	ttl := s.Cfg.TokenExpireSeconds
	if req.ExpiresInSeconds != nil {
		ttl = *req.ExpiresInSeconds
		if ttl <= 0 || ttl > maxTokenTTLSeconds {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "expires_in_seconds must be between 1 and 31536000",
			})
			return
		}
	}

	pat, expiresAt, err := s.issueToken(r.Context(), user, name, ttl)
	if err != nil {
		log.Printf("tokens: creating: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create token"})
		return
	}

	writeJSON(w, http.StatusCreated, tokenResponse{
		Token:     pat.Plaintext,
		TokenType: "Bearer",
		Prefix:    pat.Prefix,
		ExpiresAt: expiresAt,
		Warning:   "Copy this token now. It is stored only as a hash and cannot be shown again.",
	})
}

// handleRevokeToken revokes one of the caller's tokens.
//
// Revoking a token that belongs to someone else returns 404, not 403: a 403
// would confirm that the ID exists, letting a caller enumerate other users'
// tokens. Ownership is enforced in the WHERE clause, never by loading the row
// and comparing afterwards.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeUnauthorized(w)
		return
	}

	tokenID, err := uuid.Parse(chi.URLParam(r, "tokenID"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid token id"})
		return
	}

	res := s.DB.WithContext(r.Context()).
		Model(&models.APIToken{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL", tokenID, user.ID).
		UpdateColumn("revoked_at", time.Now().UTC())
	if res.Error != nil {
		log.Printf("tokens: revoking: %v", res.Error)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not revoke token"})
		return
	}
	if res.RowsAffected != 1 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "token not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"message": "Token revoked"})
}
