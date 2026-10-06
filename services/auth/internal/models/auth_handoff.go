package models

import (
	"time"

	"github.com/google/uuid"
)

// AuthHandoff is a single-use, short-lived code that bridges the OAuth callback
// to a single-page app.
//
// The callback is a top-level browser navigation, so its response body is not
// readable by the SPA's JavaScript. Rather than putting the real token in a URL,
// the callback redirects with a handoff code and the SPA trades that code for a
// token over a fetch it can actually read.
//
// The handoff deliberately records only the user, never a token: no access token
// exists yet at this point. One is minted during the exchange, so a token's
// plaintext still only ever appears in the single response that creates it.
type AuthHandoff struct {
	ID     uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID uuid.UUID `json:"user_id" gorm:"type:uuid;not null;index:idx_auth_handoffs_user_id"`

	// CodeHash is the SHA-256 of the handoff code, hashed for the same reason
	// tokens are: a database leak must not yield usable credentials.
	CodeHash string `json:"-" gorm:"size:64;not null;uniqueIndex:idx_auth_handoffs_code_hash"`

	// TokenName carries the ?name= label from /auth/{provider}/issue through to
	// the token the exchange mints, so the SPA flow labels tokens the same way
	// the direct flow does.
	TokenName string `json:"token_name" gorm:"size:255;not null;default:'API token'"`

	// RequestedPermissions carries ?permissions= across the handoff, comma
	// separated. These are requested, not granted: the exchange still
	// intersects them with the account's ceiling, so a tampered handoff row
	// could only ever ask for something the database already permits.
	RequestedPermissions string `json:"requested_permissions" gorm:"not null;default:''"`

	// RecoveryCodes carries freshly minted codes, in the clear, from the
	// callback that created an account to the exchange that returns them. This
	// is the only place a recovery code exists unhashed at rest; the row lives
	// at most handoffTTL and handleExchange blanks this the moment it reads it.
	//
	// Never serialized, for the same reason the codes are hashed everywhere
	// else.
	RecoveryCodes string `json:"-" gorm:"not null;default:''"`

	ExpiresAt time.Time `json:"expires_at" gorm:"not null"`

	// ConsumedAt enforces single use. It is set by a conditional UPDATE so two
	// concurrent exchanges cannot both succeed.
	ConsumedAt *time.Time `json:"consumed_at"`

	CreatedAt time.Time `json:"created_at" gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (AuthHandoff) TableName() string { return "auth_handoffs" }
