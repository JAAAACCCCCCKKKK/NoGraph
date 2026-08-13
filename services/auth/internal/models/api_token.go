package models

import (
	"time"

	"github.com/google/uuid"
)

// APIToken is a personal access token: the credential non-browser clients use
// to authenticate. Only the SHA-256 hash is stored, so a leaked database does
// not yield usable tokens and the plaintext can never be shown again after the
// moment it is minted.
type APIToken struct {
	ID     uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID uuid.UUID `json:"user_id" gorm:"type:uuid;not null;index:idx_api_tokens_user_id"`

	// Name is a human label so a user can tell their tokens apart when
	// revoking one.
	Name string `json:"name" gorm:"size:255;not null"`

	// Prefix is the leading, non-secret slice of the token, kept in clear so
	// the UI can show "ngp_A1b2C3d4…" without holding the secret.
	Prefix string `json:"prefix" gorm:"size:16;not null"`

	// TokenHash is never serialized — the json:"-" tag is load-bearing.
	TokenHash string `json:"-" gorm:"size:64;not null;uniqueIndex:idx_api_tokens_token_hash"`

	CreatedAt  time.Time  `json:"created_at" gorm:"not null;default:now()"`
	LastUsedAt *time.Time `json:"last_used_at"`

	// ExpiresAt nil means the token never expires.
	ExpiresAt *time.Time `json:"expires_at"`

	// RevokedAt nil means the token is live. Revocation is a soft delete so an
	// audit trail survives.
	RevokedAt *time.Time `json:"revoked_at"`
}

// TableName pins the table name.
func (APIToken) TableName() string { return "api_tokens" }

// IsUsable reports whether the token may authenticate a request right now.
func (t *APIToken) IsUsable(now time.Time) bool {
	if t.RevokedAt != nil {
		return false
	}
	if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
		return false
	}
	return true
}
