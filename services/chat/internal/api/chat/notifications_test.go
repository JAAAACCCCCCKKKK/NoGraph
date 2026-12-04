package chat_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/google/uuid"
)

type inboxPage struct {
	Notifications []struct {
		ID     int64
		Kind   string
		Title  string
		Link   string
		ReadAt *time.Time `json:"read_at"`
	}
	NextBefore  *int64 `json:"next_before"`
	UnreadCount int64  `json:"unread_count"`
	Version     int64
}

type inboxState struct {
	UnreadCount int64 `json:"unread_count"`
	Version     int64
}

func (e *env) notify(title string, recipients ...uuid.UUID) {
	e.t.Helper()
	if _, err := e.chat.Inbox.Deliver(context.Background(), uuid.New(), recipients,
		inbox.Notification{Kind: "forum.reply", Title: title, Link: "/threads/1"}, time.Now()); err != nil {
		e.t.Fatalf("Deliver: %v", err)
	}
}

func TestTheInboxOverREST(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.notify("first", alice.ID)
	e.notify("second", alice.ID)
	e.notify("third", alice.ID)
	e.notify("for bob", bob.ID)

	if got := e.do("GET", "/notifications", "", nil, nil); got != http.StatusUnauthorized {
		t.Errorf("an inbox without a token = %d, want 401", got)
	}

	// Newest first, a page at a time, with the whole inbox's unread count.
	var page inboxPage
	e.must(http.StatusOK, "GET", "/notifications?limit=2", "ngp_alice", nil, &page)
	if len(page.Notifications) != 2 || page.Notifications[0].Title != "third" || page.Notifications[1].Title != "second" {
		t.Fatalf("first page = %+v, want third then second", page.Notifications)
	}
	if page.UnreadCount != 3 || page.NextBefore == nil {
		t.Errorf("unread_count %d, next_before %v; want 3 and a cursor", page.UnreadCount, page.NextBefore)
	}
	var rest inboxPage
	e.must(http.StatusOK, "GET", fmt.Sprintf("/notifications?before=%d", *page.NextBefore), "ngp_alice", nil, &rest)
	if len(rest.Notifications) != 1 || rest.Notifications[0].Title != "first" || rest.NextBefore != nil {
		t.Errorf("last page = %+v (next %v), want first alone", rest.Notifications, rest.NextBefore)
	}

	// Reading one: unread=1 drops it and the count follows.
	third := page.Notifications[0].ID
	if page.Version != 3 {
		t.Errorf("version after three arrivals = %d, want 3", page.Version)
	}
	var state inboxState
	e.must(http.StatusOK, "POST", fmt.Sprintf("/notifications/%d/read", third), "ngp_alice", nil, &state)
	if state != (inboxState{UnreadCount: 2, Version: 4}) {
		t.Errorf("after marking one read: %+v, want 2 unread at version 4", state)
	}
	// Again: nothing changes, so the version does not move.
	e.must(http.StatusOK, "POST", fmt.Sprintf("/notifications/%d/read", third), "ngp_alice", nil, &state)
	if state != (inboxState{UnreadCount: 2, Version: 4}) {
		t.Errorf("marking it read again: %+v, want it unchanged", state)
	}
	var unread inboxPage
	e.must(http.StatusOK, "GET", "/notifications?unread=1", "ngp_alice", nil, &unread)
	if len(unread.Notifications) != 2 || unread.UnreadCount != 2 {
		t.Errorf("unread view = %+v (%d unread), want second and first", unread.Notifications, unread.UnreadCount)
	}

	// Another actor's notification is not there to mark.
	var bobs inboxPage
	e.must(http.StatusOK, "GET", "/notifications", "ngp_bob", nil, &bobs)
	if len(bobs.Notifications) != 1 || bobs.Notifications[0].Title != "for bob" {
		t.Fatalf("bob's inbox = %+v, want his own alone", bobs.Notifications)
	}
	if got := e.do("POST", fmt.Sprintf("/notifications/%d/read", bobs.Notifications[0].ID), "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("marking someone else's read = %d, want 404", got)
	}

	e.must(http.StatusOK, "POST", "/notifications/read-all", "ngp_alice", nil, &state)
	if state != (inboxState{UnreadCount: 0, Version: 5}) {
		t.Errorf("after read-all: %+v, want none unread at version 5", state)
	}
	e.must(http.StatusOK, "GET", "/notifications", "ngp_alice", nil, &page)
	if page.UnreadCount != 0 || page.Version != 5 {
		t.Errorf("listing after read-all: %d unread at version %d, want 0 at 5", page.UnreadCount, page.Version)
	}
	e.must(http.StatusOK, "GET", "/notifications", "ngp_bob", nil, &bobs)
	if bobs.UnreadCount != 1 {
		t.Errorf("bob has %d unread after alice read all of hers, want 1", bobs.UnreadCount)
	}

	for _, path := range []string{"/notifications?before=0", "/notifications?before=x"} {
		if got := e.do("GET", path, "ngp_alice", nil, nil); got != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", path, got)
		}
	}
	if got := e.do("POST", "/notifications/x/read", "ngp_alice", nil, nil); got != http.StatusBadRequest {
		t.Errorf("a malformed id = %d, want 400", got)
	}
}

// A notification reaches an open socket as the stored entry, id and all, so
// a client can mark it read without fetching the inbox.
func TestANewNotificationIsPushedWithItsID(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	s := e.socket("ngp_alice")

	e.notify("Bob replied to Hello", alice.ID)
	frame := s.expect("notification")
	d := data(frame)["notification"].(obj)
	if d["title"] != "Bob replied to Hello" || d["kind"] != "forum.reply" || d["read_at"] != nil {
		t.Errorf("notification frame = %v", frame)
	}
	if data(frame)["unread_count"] != float64(1) || data(frame)["version"] != float64(1) {
		t.Errorf("notification frame state = %v, want 1 unread at version 1", data(frame))
	}
	id, ok := d["id"].(float64)
	if !ok || id <= 0 {
		t.Fatalf("the frame carries no id: %v", frame)
	}
	e.must(http.StatusOK, "POST", fmt.Sprintf("/notifications/%d/read", int64(id)), "ngp_alice", nil, nil)
}

// Forgetting a deleted token takes its inbox with it, and nothing new is
// stored for it afterwards.
func TestForgetActorEmptiesTheInbox(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.notify("before", alice.ID, bob.ID)

	if err := e.chat.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Fatalf("ForgetActor: %v", err)
	}
	stored, err := e.chat.Inbox.Deliver(context.Background(), uuid.New(), []uuid.UUID{alice.ID, bob.ID},
		inbox.Notification{Kind: "forum.reply", Title: "after"}, time.Now())
	if err != nil || stored != 1 {
		t.Fatalf("delivering after forgetting = %d, %v; want 1 (bob alone), nil", stored, err)
	}

	var n int64
	if err := e.db.Table("notifications").Where("actor_id = ?", alice.ID).Count(&n).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if n != 0 {
		t.Errorf("the forgotten actor has %d notification(s) left, want 0", n)
	}
	var bobs inboxPage
	e.must(http.StatusOK, "GET", "/notifications", "ngp_bob", nil, &bobs)
	if len(bobs.Notifications) != 2 {
		t.Errorf("bob's inbox holds %d, want both: forgetting alice is not forgetting him", len(bobs.Notifications))
	}
}
