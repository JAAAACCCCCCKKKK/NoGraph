package models

import (
	"time"

	"github.com/google/uuid"
)

// User is an account, and deliberately holds nothing that identifies a person:
// no name, no email, no password. Who the account belongs to is knowable only
// through the linked OAuthIdentity rows, and only to whoever can read the
// provider's own records. What remains is what the service needs to run: a
// stable ID to own tokens and a quota. Authorization is not here either — it
// hangs off individual tokens, via UserPermission and TokenPermission.
type User struct {
	ID uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`

	// MaxTokens caps how many APIToken rows this user may own. The count it
	// caps includes revoked tokens — see the RevokedAt comment on APIToken.
	MaxTokens int `json:"max_tokens" gorm:"not null;default:5"`

	// RecoveryCodes holds the SHA-256 hashes of this account's unused recovery
	// codes, joined by RecoveryCodeSeparator. Hashes, never the codes: a
	// recovery code authorizes deleting a token, so it is a credential and
	// follows the same storage rule as APIToken.TokenHash.
	//
	// Never serialized — the json:"-" tag is load-bearing, exactly as it is on
	// TokenHash. Codes are consumed as they are used, so this shrinks over the
	// life of an account and an empty string means recovery is no longer
	// possible.
	RecoveryCodes string `json:"-" gorm:"not null;default:''"`

	CreatedAt time.Time `json:"created_at" gorm:"not null;default:now()"`
}

// TableName pins the table name; GORM's default naming strategy is only
// consulted when this is absent.
func (User) TableName() string { return "users" }

// OAuthIdentity links a User to an account at an external identity provider.
// It is the only place an external identifier is stored, which makes it the
// single thing to look at when asking "is this the same person as before?".
//
// Provider and ProviderUserID share the uniqueIndex name
// idx_oauth_identities_provider_user, which makes it a single composite
// UNIQUE (provider, provider_user_id) rather than two separate indices. A
// given provider account therefore maps to at most one User, so the login
// upsert can safely key on that pair — and so a banned user cannot escape the
// ban by logging in again with the same GitHub account.
type OAuthIdentity struct {
	ID             uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID         uuid.UUID `json:"user_id" gorm:"type:uuid;not null;index:idx_oauth_identities_user_id"`
	Provider       string    `json:"provider" gorm:"size:64;not null;uniqueIndex:idx_oauth_identities_provider_user"`
	ProviderUserID string    `json:"provider_user_id" gorm:"size:255;not null;uniqueIndex:idx_oauth_identities_provider_user"`
	CreatedAt      time.Time `json:"created_at" gorm:"not null;default:now()"`
}

// TableName pins the table name. Without it GORM would derive
// "o_auth_identities" from the OAuth prefix, which would not match migrations.
func (OAuthIdentity) TableName() string { return "oauth_identities" }
