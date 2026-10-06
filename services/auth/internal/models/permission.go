package models

import (
	"time"

	"github.com/google/uuid"
)

// Permission names known to the code. The database is the authority on which
// permissions exist — these constants only name rows that must already be in
// the catalog, and a test asserts that every one of them resolves.
//
// A future migration seeding a new permission must not name it "TRUE" or
// "FALSE" (all-caps, exact): internal/api/authcache caches a token's granted
// permissions alongside its validity flag in one Redis sorted set, and that
// flag is written as the literal member "TRUE"/"FALSE". A permission sharing
// that exact name would be indistinguishable from the flag once cached, so
// authcache.ValidPermissionName refuses to write one — silently dropping it
// from the cached entry rather than granting or corrupting anything, but a
// permission by that name would then be effectively unusable for any request
// served from cache.
const (
	// PermTokensRevoke allows revoking any user's token, which is the
	// moderation power that users.is_superuser used to carry.
	PermTokensRevoke = "tokens.revoke"

	// PermTokensImmune marks a token that no one else may revoke. It is
	// checked on the *target* of a revocation, never on the caller, so it is
	// the one permission that grants nothing to the token holding it.
	PermTokensImmune = "tokens.immune"

	// PermForumModerate and PermChatModerate are never checked in this
	// service. They are exercised by the forum and chat services, which learn
	// a token's permissions from verify; the constants exist so the catalog
	// test covers the rows those services depend on.
	PermForumModerate = "forum.moderate"
	PermChatModerate  = "chat.moderate"
)

// Permission is one named power. The catalog is seeded by migration and read at
// mint time; nothing in the request path writes it.
type Permission struct {
	ID          uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Name        string    `json:"name" gorm:"size:64;not null;uniqueIndex:idx_permissions_name"`
	Description string    `json:"description" gorm:"not null;default:''"`
	CreatedAt   time.Time `json:"created_at" gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (Permission) TableName() string { return "permissions" }

// UserPermission is the ceiling: the set a user's tokens may draw from. Holding
// one grants no power on its own — a token still has to request it at login.
//
// No handler writes this table. Privilege enters the system only through the
// database, which keeps the escalation surface at zero: there is no endpoint
// that could be tricked into widening someone's ceiling.
type UserPermission struct {
	UserID       uuid.UUID `json:"user_id" gorm:"type:uuid;primaryKey"`
	PermissionID uuid.UUID `json:"permission_id" gorm:"type:uuid;primaryKey"`
	GrantedAt    time.Time `json:"granted_at" gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (UserPermission) TableName() string { return "user_permissions" }

// TokenPermission is an actual grant on one token. The set is written once, in
// the transaction that mints the token, and never widened afterwards — a
// token's powers cannot grow under it while it is in use.
type TokenPermission struct {
	TokenID      uuid.UUID `json:"token_id" gorm:"type:uuid;primaryKey"`
	PermissionID uuid.UUID `json:"permission_id" gorm:"type:uuid;primaryKey"`
	GrantedAt    time.Time `json:"granted_at" gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (TokenPermission) TableName() string { return "token_permissions" }
