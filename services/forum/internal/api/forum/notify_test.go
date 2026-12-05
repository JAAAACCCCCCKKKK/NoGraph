package forum_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/outbox"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/testdb"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// idlePublisher stands in for the broker in tests that only look at what was
// recorded; the relay is never started, so it is never called.
type idlePublisher struct{}

func (idlePublisher) Publish(context.Context, string, string, []byte) error { return nil }

type outboxRow struct {
	RoutingKey string
	Payload    []byte
}

func outboxRows(t *testing.T, db *gorm.DB) []outboxRow {
	t.Helper()
	var rows []outboxRow
	if err := db.Table("outbox_events").Select("routing_key", "payload").Order("created_at").Scan(&rows).Error; err != nil {
		t.Fatalf("reading the outbox: %v", err)
	}
	return rows
}

// With a broker, a reply's notification is recorded with the reply - in the
// outbox, for the relay to carry to chat - and chat's Notify RPC is not used.
func TestAReplyRecordsItsNotificationInTheOutbox(t *testing.T) {
	db := testdb.New(t)
	e := newEnvWithOutbox(t, db, outbox.New(db, idlePublisher{}))
	e.board("general")
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Bob"}, nil)
	threadID := e.thread("ngp_alice", "general", "Hello")

	// Replying to your own thread notifies nobody.
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_alice", obj{"body": "bump"}, nil)
	if rows := outboxRows(t, db); len(rows) != 0 {
		t.Fatalf("a reply to one's own thread recorded %d notification(s)", len(rows))
	}

	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "hi alice"}, nil)
	rows := outboxRows(t, db)
	if len(rows) != 1 {
		t.Fatalf("%d notification(s) recorded for a reply, want 1", len(rows))
	}
	if rows[0].RoutingKey != "notification.forum.reply" {
		t.Errorf("routing key = %q, want notification.forum.reply", rows[0].RoutingKey)
	}
	var event eventsv1.NotificationEvent
	if err := proto.Unmarshal(rows[0].Payload, &event); err != nil {
		t.Fatalf("payload is not a NotificationEvent: %v", err)
	}
	if ids := event.GetRecipientIds(); len(ids) != 1 || ids[0] != alice.ID.String() {
		t.Errorf("recipients = %v, want the thread's author %s", ids, alice.ID)
	}
	n := event.GetNotification()
	if n.GetKind() != "forum.reply" || n.GetTitle() != "Bob replied to Hello" ||
		n.GetBody() != "hi alice" || n.GetLink() != "/threads/"+threadID {
		t.Errorf("notification = %v", n)
	}

	if sent := e.chat.notifications(); len(sent) != 0 {
		t.Errorf("chat's Notify RPC was called %d time(s) with a broker configured", len(sent))
	}
}

// A reply that is refused records nothing: the notification belongs to the
// reply's transaction.
func TestARefusedReplyRecordsNoNotification(t *testing.T) {
	db := testdb.New(t)
	e := newEnvWithOutbox(t, db, outbox.New(db, idlePublisher{}))
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_mod", "forum.moderate")
	threadID := e.thread("ngp_alice", "general", "Hello")
	e.must(http.StatusOK, "PATCH", "/threads/"+threadID, "ngp_mod", obj{"locked": true}, nil)

	if got := e.do("POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "too late"}, nil); got != http.StatusForbidden {
		t.Fatalf("replying to a locked thread = %d, want 403", got)
	}
	if rows := outboxRows(t, db); len(rows) != 0 {
		t.Errorf("a refused reply recorded %d notification(s)", len(rows))
	}
}

// Chat refuses a title longer than 200 characters, and a thread's title alone
// may be that long, so the forum cuts the title to fit instead of sending
// something that would be refused.
func TestAReplyNotificationTitleFitsChatsLimit(t *testing.T) {
	db := testdb.New(t)
	e := newEnvWithOutbox(t, db, outbox.New(db, idlePublisher{}))
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Bob"}, nil)
	threadID := e.thread("ngp_alice", "general", strings.Repeat("长", 200))

	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": strings.Repeat("字", 1000)}, nil)
	rows := outboxRows(t, db)
	if len(rows) != 1 {
		t.Fatalf("%d notification(s) recorded, want 1", len(rows))
	}
	var event eventsv1.NotificationEvent
	if err := proto.Unmarshal(rows[0].Payload, &event); err != nil {
		t.Fatalf("payload is not a NotificationEvent: %v", err)
	}
	title, body := event.GetNotification().GetTitle(), event.GetNotification().GetBody()
	if n := utf8.RuneCountInString(title); n != 200 || !strings.HasPrefix(title, "Bob replied to ") || !strings.HasSuffix(title, "…") {
		t.Errorf("title is %d characters (%q...), want exactly 200 ending in an ellipsis", n, string([]rune(title)[:20]))
	}
	if n := utf8.RuneCountInString(body); n > 140 {
		t.Errorf("body is %d characters, want at most 140", n)
	}
}

// With a broker, deleting a thread is announced - recorded with the deletion,
// for the relay to carry to chat - and only once, however many requests
// arrive to delete it.
func TestADeletedThreadIsAnnouncedOnce(t *testing.T) {
	db := testdb.New(t)
	e := newEnvWithOutbox(t, db, outbox.New(db, idlePublisher{}))
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	threadID := e.thread("ngp_alice", "general", "Hello")

	// Someone who may not delete it announces nothing.
	e.must(http.StatusForbidden, "DELETE", "/threads/"+threadID, "ngp_bob", nil, nil)
	if rows := outboxRows(t, db); len(rows) != 0 {
		t.Fatalf("a refused deletion recorded %d event(s)", len(rows))
	}

	// Several deletions at once: each may get past the lookup, but only the
	// one that deletes the thread announces it. (Twelve, released together,
	// stay inside the per-actor burst of 20.)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e.do("DELETE", "/threads/"+threadID, "ngp_alice", nil, nil)
		}()
	}
	close(start)
	wg.Wait()
	e.must(http.StatusNotFound, "DELETE", "/threads/"+threadID, "ngp_alice", nil, nil)

	rows := outboxRows(t, db)
	if len(rows) != 1 {
		t.Fatalf("%d event(s) recorded for one deletion, want 1", len(rows))
	}
	if rows[0].RoutingKey != outbox.ThreadDeletedKey {
		t.Errorf("routing key = %q, want %q", rows[0].RoutingKey, outbox.ThreadDeletedKey)
	}
	var event eventsv1.ThreadDeletedEvent
	if err := proto.Unmarshal(rows[0].Payload, &event); err != nil {
		t.Fatalf("payload is not a ThreadDeletedEvent: %v", err)
	}
	if event.GetThreadId() != threadID || event.GetTitle() != "Hello" || event.GetBoardSlug() != "general" {
		t.Errorf("event = %v, want thread %s, title Hello, board general", &event, threadID)
	}
	if _, err := uuid.Parse(event.GetEventId()); err != nil || event.GetOccurredAt() == nil {
		t.Errorf("event id %q and occurred_at %v: want a UUID and a time", event.GetEventId(), event.GetOccurredAt())
	}
}
