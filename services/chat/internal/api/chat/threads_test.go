package chat_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/chat"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/google/uuid"
)

// threadRoom makes a room of owner's attached to a new forum thread, and
// returns the room's id and the thread's.
func (e *env) threadRoom(owner, kind string) (room, thread string) {
	e.t.Helper()
	thread = uuid.NewString()
	e.forum.mu.Lock()
	e.forum.threads[thread] = true
	e.forum.mu.Unlock()
	var out struct{ ID string }
	e.must(http.StatusCreated, "POST", "/rooms", owner, obj{"name": "about the thread", "kind": kind, "thread_id": thread}, &out)
	return out.ID, thread
}

func deletedThread(thread, title string) events.DeletedThread {
	return events.DeletedThread{
		EventID: uuid.New(), ThreadID: uuid.MustParse(thread), Title: title,
		OccurredAt: time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC),
	}
}

type inboxEntries struct {
	Notifications []struct {
		Kind, Title, Body, Link string
		OccurredAt              time.Time `json:"occurred_at"`
	}
}

func (e *env) inbox(token string) inboxEntries {
	e.t.Helper()
	var page inboxEntries
	e.must(http.StatusOK, "GET", "/notifications", token, nil, &page)
	return page
}

// The room outlives its thread: same members, same messages, no longer
// pointing at the thread. Its members are told, in their inboxes and live;
// nobody else is.
func TestADeletedThreadsRoomStaysAndItsMembersAreTold(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_carol")
	room, thread := e.threadRoom("ngp_alice", "public")
	e.must(http.StatusOK, "POST", "/rooms/"+room+"/join", "ngp_bob", nil, nil)
	e.must(http.StatusCreated, "POST", "/rooms/"+room+"/messages", "ngp_bob", obj{"body": "before"}, nil)
	bob := e.socket("ngp_bob")

	gone := deletedThread(thread, "Hello")
	if err := e.chat.DetachDeletedThread(context.Background(), gone); err != nil {
		t.Fatalf("DetachDeletedThread: %v", err)
	}

	frame := data(bob.expect("room.thread_deleted"))
	if frame["room_id"] != room || frame["thread_id"] != thread || frame["title"] != "Hello" {
		t.Errorf("room.thread_deleted = %v, want room %s, thread %s, title Hello", frame, room, thread)
	}

	var got struct {
		ID       string
		Kind     string
		ThreadID *string `json:"thread_id"`
	}
	e.must(http.StatusOK, "GET", "/rooms/"+room, "ngp_alice", nil, &got)
	if got.ID != room || got.Kind != "public" || got.ThreadID != nil {
		t.Errorf("room after its thread went = %+v, want the same public room with no thread_id", got)
	}
	var byThread struct{ Rooms []struct{ ID string } }
	e.must(http.StatusOK, "GET", "/rooms/public?thread_id="+thread, "ngp_alice", nil, &byThread)
	if len(byThread.Rooms) != 0 {
		t.Errorf("looking the room up by the deleted thread found %+v, want nothing", byThread.Rooms)
	}
	var members struct{ Members []struct{ Role string } }
	e.must(http.StatusOK, "GET", "/rooms/"+room+"/members", "ngp_alice", nil, &members)
	if len(members.Members) != 2 {
		t.Errorf("%d member(s) after the thread went, want both still there", len(members.Members))
	}
	var history struct{ Messages []struct{ Body string } }
	e.must(http.StatusOK, "GET", "/rooms/"+room+"/messages", "ngp_bob", nil, &history)
	if len(history.Messages) != 1 || history.Messages[0].Body != "before" {
		t.Errorf("messages after the thread went = %+v, want the one sent before", history.Messages)
	}

	for _, token := range []string{"ngp_alice", "ngp_bob"} {
		entries := e.inbox(token).Notifications
		if len(entries) != 1 {
			t.Fatalf("%s has %d notification(s), want 1", token, len(entries))
		}
		n := entries[0]
		if n.Kind != chat.ThreadGoneKind || n.Title != `The thread "Hello" was deleted` ||
			!strings.Contains(n.Body, `Room "about the thread"`) || n.Link != "/rooms/"+room ||
			!n.OccurredAt.Equal(gone.OccurredAt) {
			t.Errorf("%s was told %+v", token, n)
		}
	}
	if entries := e.inbox("ngp_carol").Notifications; len(entries) != 0 {
		t.Errorf("someone outside the room was told: %+v", entries)
	}

	// The detached room has let go of the thread's id. (The real forum
	// would now refuse to attach anything to it; this stub still vouches
	// for it, which is what shows the id is free.)
	if got := e.do("POST", "/rooms", "ngp_alice", obj{"name": "again", "thread_id": thread}, nil); got != http.StatusCreated {
		t.Errorf("attaching a new room to the thread's id = %d, want the id free", got)
	}
}

// Delivery is at least once. A repeat - after everything was done, or after
// the members were told but before the room was detached - tells nobody twice.
func TestADeletedThreadIsHandledOnceHoweverOftenItArrives(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	room, thread := e.threadRoom("ngp_alice", "private")
	gone := deletedThread(thread, "Hello")

	// The crash case: the members were told, the room still points at the
	// thread.
	if _, err := e.chat.Inbox.Deliver(context.Background(), gone.EventID, []uuid.UUID{alice.ID},
		inbox.Notification{Kind: chat.ThreadGoneKind, Title: "told already"}, gone.OccurredAt); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	for range 3 {
		if err := e.chat.DetachDeletedThread(context.Background(), gone); err != nil {
			t.Fatalf("DetachDeletedThread: %v", err)
		}
	}

	if entries := e.inbox("ngp_alice").Notifications; len(entries) != 1 {
		t.Errorf("%d notification(s) after repeats, want 1", len(entries))
	}
	var got struct {
		ThreadID *string `json:"thread_id"`
	}
	e.must(http.StatusOK, "GET", "/rooms/"+room, "ngp_alice", nil, &got)
	if got.ThreadID != nil {
		t.Errorf("thread_id = %v after repeats, want none", *got.ThreadID)
	}

	// A thread nobody made a room for is nothing to do.
	if err := e.chat.DetachDeletedThread(context.Background(), deletedThread(uuid.NewString(), "x")); err != nil {
		t.Errorf("a thread without a room: %v", err)
	}
}

// A room bigger than one notification may name is told in full, and a title
// at the forum's limit still fits the inbox's.
func TestEveryMemberOfABigRoomIsToldWithinTheLimits(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	room, thread := e.threadRoom("ngp_alice", "public")
	for range inbox.MaxRecipients {
		if err := e.db.Exec("INSERT INTO room_members (room_id, actor_id) VALUES (?, ?)", room, uuid.New()).Error; err != nil {
			t.Fatalf("adding a member: %v", err)
		}
	}

	title := strings.Repeat("話", 200)
	if err := e.chat.DetachDeletedThread(context.Background(), deletedThread(thread, title)); err != nil {
		t.Fatalf("DetachDeletedThread: %v", err)
	}

	var told int64
	if err := e.db.Table("notifications").Where("kind = ?", chat.ThreadGoneKind).Count(&told).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if told != inbox.MaxRecipients+1 {
		t.Errorf("%d member(s) told, want all %d", told, inbox.MaxRecipients+1)
	}
	entries := e.inbox("ngp_alice").Notifications
	if len(entries) != 1 || utf8.RuneCountInString(entries[0].Title) > 200 || !strings.HasSuffix(entries[0].Title, `…" was deleted`) {
		t.Errorf("a long title was told as %+v, want it cut to fit", entries)
	}
}

// A failure is returned, not swallowed: the worker retries on it.
func TestDetachingReportsADatabaseFailure(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.chat.DetachDeletedThread(ctx, deletedThread(uuid.NewString(), "x")); err == nil {
		t.Error("DetachDeletedThread reported success on a cancelled context")
	}
}
