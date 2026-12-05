package chat

import (
	"context"
	"errors"
	"fmt"
	"log"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ThreadGoneKind is the kind of the notification a room's members get when
// the forum thread the room was attached to is deleted.
const ThreadGoneKind = "chat.thread_deleted"

// threadTitleRoom is how much of a deleted thread's title fits in the
// notification's title around the words that frame it.
const threadTitleRoom = 175

// threadDeletedEvent is the room.thread_deleted frame: the room it is sent
// to has been detached from the thread named.
type threadDeletedEvent struct {
	RoomID   uuid.UUID `json:"room_id"`
	ThreadID uuid.UUID `json:"thread_id"`
	Title    string    `json:"title"`
}

// DetachDeletedThread is what deleting a forum thread does to the room
// attached to it, if there is one.
//
// The room stays as it was - its kind, members, owner and messages - but stops
// pointing at the thread: it reports no thread_id, and looking a room up by
// the thread finds nothing. Each member is told in their inbox, so it reaches
// them whether or not they are online, and anyone in the room live is sent
// room.thread_deleted.
//
// It runs at least once for each thread.deleted event, so it is safe to
// repeat. The members are told first, keyed on the event's ID, and the room is
// detached after: a repeat that follows a crash between the two stores
// nothing twice and then detaches, and a repeat after both finds no room. The
// live frame follows the detach and, like every push, is best effort.
func (h *Handler) DetachDeletedThread(ctx context.Context, gone events.DeletedThread) error {
	var room models.Room
	err := h.DB.WithContext(ctx).Where("thread_id = ?", gone.ThreadID).Take(&room).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("finding the room of thread %s: %w", gone.ThreadID, err)
	}

	var members []uuid.UUID
	if err := h.DB.WithContext(ctx).Model(&models.RoomMember{}).
		Where("room_id = ?", room.ID).Order("actor_id").
		Pluck("actor_id", &members).Error; err != nil {
		return fmt.Errorf("listing the members of room %s: %w", room.ID, err)
	}
	// One notification names at most inbox.MaxRecipients actors; a bigger
	// room is told in batches, all under the event's ID.
	n := threadGoneNotification(room, gone.Title)
	for start := 0; start < len(members); start += inbox.MaxRecipients {
		batch := members[start:min(start+inbox.MaxRecipients, len(members))]
		if _, err := h.Inbox.Deliver(ctx, gone.EventID, batch, n, gone.OccurredAt); err != nil {
			return fmt.Errorf("telling room %s its thread was deleted: %w", room.ID, err)
		}
	}

	res := h.DB.WithContext(ctx).Model(&models.Room{}).
		Where("id = ? AND thread_id = ?", room.ID, gone.ThreadID).
		Update("thread_id", nil)
	if res.Error != nil {
		return fmt.Errorf("detaching room %s from thread %s: %w", room.ID, gone.ThreadID, res.Error)
	}
	if res.RowsAffected > 0 {
		h.Hub.Emit(ctx, roomTopic(room.ID), "room.thread_deleted",
			threadDeletedEvent{RoomID: room.ID, ThreadID: gone.ThreadID, Title: gone.Title})
		log.Printf("chat: detached room %s from deleted thread %s; told %d member(s)", room.ID, gone.ThreadID, len(members))
	}
	return nil
}

// threadGoneNotification is what a room's members are told when its thread is
// deleted. It fits the inbox's limits whatever the thread was called.
func threadGoneNotification(room models.Room, threadTitle string) inbox.Notification {
	title := "A thread was deleted"
	if threadTitle != "" {
		title = `The thread "` + clip(threadTitle, threadTitleRoom) + `" was deleted`
	}
	return inbox.Notification{
		Kind:  ThreadGoneKind,
		Title: title,
		Body: `Room "` + room.Name + `" was attached to it. The room stays, with its members and ` +
			`messages; it is no longer attached to a thread.`,
		Link: "/rooms/" + room.ID.String(),
	}
}

// clip shortens s to at most n characters, marking the cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
