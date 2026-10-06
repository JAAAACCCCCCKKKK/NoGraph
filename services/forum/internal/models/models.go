// Package models holds the GORM models. The schema itself is owned by the
// versioned SQL in migrations/; these structs describe it but never create it.
package models

import (
	"time"

	"github.com/google/uuid"
)

// PermModerate is the one permission this service checks. It is granted by
// the auth service and arrives with every verified token; see
// docs/API.md in services/auth.
const PermModerate = "forum.moderate"

// Profile is what an actor chooses to be called.
type Profile struct {
	ActorID     uuid.UUID `gorm:"type:uuid;primaryKey"`
	DisplayName string    `gorm:"size:40;not null"`
	CreatedAt   time.Time `gorm:"not null;default:now()"`
	UpdatedAt   time.Time `gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (Profile) TableName() string { return "profiles" }

// Board is a top-level category of threads.
type Board struct {
	ID          uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Slug        string    `gorm:"size:40;not null"`
	Name        string    `gorm:"size:80;not null"`
	Description string    `gorm:"not null;default:''"`
	CreatedBy   uuid.UUID `gorm:"type:uuid;not null"`
	CreatedAt   time.Time `gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (Board) TableName() string { return "boards" }

// Thread is a conversation within a board.
type Thread struct {
	ID         uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	BoardID    uuid.UUID `gorm:"type:uuid;not null"`
	AuthorID   uuid.UUID `gorm:"type:uuid;not null"`
	Title      string    `gorm:"size:200;not null"`
	Pinned     bool      `gorm:"not null;default:false"`
	Locked     bool      `gorm:"not null;default:false"`
	PostCount  int       `gorm:"not null;default:0"`
	LastPostAt time.Time `gorm:"not null;default:now()"`
	CreatedAt  time.Time `gorm:"not null;default:now()"`
	UpdatedAt  time.Time `gorm:"not null;default:now()"`
	// DeletedAt is a plain column, not gorm.DeletedAt: queries state
	// "deleted_at IS NULL" themselves, so nothing is filtered invisibly.
	DeletedAt *time.Time
}

// TableName pins the table name.
func (Thread) TableName() string { return "threads" }

// Post is one message in a thread.
type Post struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	ThreadID  uuid.UUID `gorm:"type:uuid;not null"`
	AuthorID  uuid.UUID `gorm:"type:uuid;not null"`
	Body      string    `gorm:"not null"`
	CreatedAt time.Time `gorm:"not null;default:now()"`
	EditedAt  *time.Time
	DeletedAt *time.Time
}

// TableName pins the table name.
func (Post) TableName() string { return "posts" }
