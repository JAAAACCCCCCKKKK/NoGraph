package models

import (
	"time"

	"github.com/google/uuid"
)

// APIToken is a personal access token: the only credential this service
// accepts. Only the SHA-256 hash is stored, so a leaked database does not yield
// usable tokens and the plaintext can never be shown again after the moment it
// is minted.
//
// Tokens do not expire. Revocation is the single reason one stops working,
// which keeps liveness a one-column question and makes the quota below the only
// thing standing between a user and unlimited credentials.
type APIToken struct {
	ID     uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID uuid.UUID `json:"user_id" gorm:"type:uuid;not null;index:idx_api_tokens_user_id"`

	// Name is a human label so a user can tell their tokens apart when
	// deleting one. It is chosen by the user at login time and is the only
	// free text this service stores, so treat it as untrusted on display.
	Name string `json:"name" gorm:"size:255;not null"`

	// Prefix is the leading, non-secret slice of the token, kept in clear so
	// the UI can show "ngp_A1b2C3d4…" without holding the secret.
	Prefix string `json:"prefix" gorm:"size:16;not null"`

	// TokenHash is never serialized — the json:"-" tag is load-bearing.
	TokenHash string `json:"-" gorm:"size:64;not null;uniqueIndex:idx_api_tokens_token_hash"`

	CreatedAt  time.Time  `json:"created_at" gorm:"not null;default:now()"`
	LastUsedAt *time.Time `json:"last_used_at"`

	// RevokedAt nil means the token is live. Revocation is permanent and
	// deliberately one-way: the row survives as a tombstone that its owner
	// cannot delete and that still consumes quota. That is the whole ban
	// mechanism — revoke a user's tokens up to their MaxTokens and they can
	// never mint another.
	RevokedAt *time.Time `json:"revoked_at"`
}

// TableName pins the table name.
func (APIToken) TableName() string { return "api_tokens" }

// IsUsable reports whether the token may authenticate a request right now.
func (t *APIToken) IsUsable() bool { return t.RevokedAt == nil }
