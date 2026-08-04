package models

import (
	"time"

	"github.com/google/uuid"
)

// User is a placeholder model representing an authenticated account.
//
// It mirrors the canonical shape used by the service: a UUID primary key, a
// unique (provider, provider_user_id) identity pair from the OAuth provider,
// and timezone-aware timestamps.
type User struct {
	ID             uuid.UUID  `json:"id" db:"id"`
	Provider       string     `json:"provider" db:"provider"`
	ProviderUserID string     `json:"provider_user_id" db:"provider_user_id"`
	Username       string     `json:"username" db:"username"`
	LoggedIn       bool       `json:"logged_in" db:"logged_in"`
	Banned         bool       `json:"banned" db:"banned"`
	CreatedAt      time.Time  `json:"created_at" db:"created_at"`
	LastLogin      *time.Time `json:"last_login,omitempty" db:"last_login"`
}
