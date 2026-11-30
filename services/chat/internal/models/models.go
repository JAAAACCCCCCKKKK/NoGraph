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
const PermModerate = "chat.moderate"

// Room kinds.
const (
	// KindPublic rooms are listed and anyone may join them.
	KindPublic = "public"
	// KindPrivate rooms are unlisted; the owner adds members.
	KindPrivate = "private"
	// KindDirect rooms have exactly two members, fixed for the room's life.
	KindDirect = "direct"
)

// Member roles.
const (
	RoleOwner  = "owner"
	RoleMember = "member"
)

// Room is a conversation.
type Room struct {
	ID   uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Kind string    `gorm:"size:10;not null"`
	Name string    `gorm:"size:80;not null;default:''"`
	// ThreadID is the forum thread the room discusses, if any.
	ThreadID *uuid.UUID `gorm:"type:uuid"`
	// DMKey identifies a direct room by its two members; nil otherwise.
	DMKey     *string   `gorm:"column:dm_key;size:73"`
	CreatedBy uuid.UUID `gorm:"type:uuid;not null"`
	CreatedAt time.Time `gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (Room) TableName() string { return "rooms" }

// RoomMember is one actor's membership of one room.
type RoomMember struct {
	RoomID   uuid.UUID `gorm:"type:uuid;primaryKey"`
	ActorID  uuid.UUID `gorm:"type:uuid;primaryKey"`
	Role     string    `gorm:"size:10;not null;default:member"`
	JoinedAt time.Time `gorm:"not null;default:now()"`
}

// TableName pins the table name.
func (RoomMember) TableName() string { return "room_members" }

// Message is one message in a room.
type Message struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	RoomID    uuid.UUID `gorm:"type:uuid;not null"`
	AuthorID  uuid.UUID `gorm:"type:uuid;not null"`
	Body      string    `gorm:"not null"`
	CreatedAt time.Time `gorm:"not null;default:now()"`
	EditedAt  *time.Time
	DeletedAt *time.Time
}

// TableName pins the table name.
func (Message) TableName() string { return "messages" }

// Notification is one entry in an actor's inbox.
type Notification struct {
	ID         int64     `gorm:"primaryKey"`
	ActorID    uuid.UUID `gorm:"type:uuid;not null"`
	EventID    uuid.UUID `gorm:"type:uuid;not null"`
	Kind       string    `gorm:"not null"`
	Title      string    `gorm:"not null"`
	Body       string    `gorm:"not null"`
	Link       string    `gorm:"not null"`
	OccurredAt time.Time `gorm:"not null"`
	CreatedAt  time.Time `gorm:"not null;default:now()"`
	ReadAt     *time.Time
}

func (Notification) TableName() string { return "notifications" }
