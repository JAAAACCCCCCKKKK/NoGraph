package models

import (
	"time"

	"github.com/google/uuid"
)

// User is a registered account. Credentials live entirely in the linked
// OAuthIdentity rows; NoGraph never stores a password.
type User struct {
	ID        uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Email     string    `json:"email" gorm:"size:255;not null"`
	Name      string    `json:"name" gorm:"size:255;not null"`
	CreatedAt time.Time `json:"created_at" gorm:"not null;default:now()"`
}

// TableName pins the table name; GORM's default naming strategy is only
// consulted when this is absent.
func (User) TableName() string { return "users" }

// OAuthIdentity links a User to an account at an external identity provider.
//
// Provider and ProviderUserID share the uniqueIndex name
// idx_oauth_identities_provider_user, which makes it a single composite
// UNIQUE (provider, provider_user_id) rather than two separate indices. A
// given provider account therefore maps to at most one User, so the login
// upsert can safely key on that pair.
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
