package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/events/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

var reply = Notification{Kind: "forum.reply", Title: "Bob replied to Hello", Body: "hi", Link: "/threads/1"}

func newStore(t *testing.T) (*Store, *gorm.DB) {
	t.Helper()
	db := testdb.New(t)
	return New(db, nil), db
}

func deliver(t *testing.T, s *Store, n Notification, recipients ...uuid.UUID) int {
	t.Helper()
	stored, err := s.Deliver(context.Background(), uuid.New(), recipients, n, time.Now())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	return stored
}

func list(t *testing.T, s *Store, actor uuid.UUID) Page {
	t.Helper()
	page, err := s.List(context.Background(), actor, false, 0, 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return page
}

func TestCheckBoundsWhatAPersonIsShown(t *testing.T) {
	ok := []Notification{
		reply,
		{Kind: "k", Title: strings.Repeat("长", maxTitle), Body: strings.Repeat("字", maxBody), Link: strings.Repeat("l", maxLink)},
	}
	for _, n := range ok {
		if err := Check(n); err != nil {
			t.Errorf("Check(%.40v) = %v, want nil", n, err)
		}
	}
	bad := map[string]Notification{
		"no kind":        {Title: "t"},
		"no title":       {Kind: "k"},
		"kind too long":  {Kind: strings.Repeat("k", maxKind+1), Title: "t"},
		"title too long": {Kind: "k", Title: strings.Repeat("长", maxTitle+1)},
		"body too long":  {Kind: "k", Title: "t", Body: strings.Repeat("字", maxBody+1)},
		"link too long":  {Kind: "k", Title: "t", Link: strings.Repeat("l", maxLink+1)},
	}
	for name, n := range bad {
		if err := Check(n); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Check = %v, want ErrInvalid", name, err)
		}
	}
}

// Limits are counted in characters, so the same title fits in any script.
func TestDeliverRefusesWhatCanNeverBeStored(t *testing.T) {
	s := New(nil, nil) // never reaches the database
	ctx := context.Background()

	if _, err := s.Deliver(ctx, uuid.New(), []uuid.UUID{uuid.New()}, Notification{Kind: "k"}, time.Now()); !errors.Is(err, ErrInvalid) {
		t.Errorf("no title: %v, want ErrInvalid", err)
	}
	if _, err := s.Deliver(ctx, uuid.New(), make([]uuid.UUID, MaxRecipients+1), reply, time.Now()); !errors.Is(err, ErrInvalid) {
		t.Errorf("too many recipients: %v, want ErrInvalid", err)
	}
	if n, err := s.Deliver(ctx, uuid.New(), nil, reply, time.Now()); n != 0 || err != nil {
		t.Errorf("nobody to tell: %d, %v; want 0, nil", n, err)
	}
}

func TestDeliverStoresOncePerRecipient(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice, bob := uuid.New(), uuid.New()
	event := uuid.New()
	occurred := time.Now().Add(-time.Hour).Truncate(time.Microsecond)

	// A recipient named twice is told once.
	stored, err := s.Deliver(ctx, event, []uuid.UUID{alice, bob, alice}, reply, occurred)
	if err != nil || stored != 2 {
		t.Fatalf("Deliver = %d, %v; want 2, nil", stored, err)
	}

	// The same event again - a redelivery - stores nothing.
	stored, err = s.Deliver(ctx, event, []uuid.UUID{alice, bob}, reply, occurred)
	if err != nil || stored != 0 {
		t.Fatalf("redelivery = %d, %v; want 0, nil", stored, err)
	}

	for _, actor := range []uuid.UUID{alice, bob} {
		page := list(t, s, actor)
		if len(page.Entries) != 1 {
			t.Fatalf("inbox of %s holds %d, want 1", actor, len(page.Entries))
		}
		e := page.Entries[0]
		if e.Kind != reply.Kind || e.Title != reply.Title || e.Body != reply.Body || e.Link != reply.Link {
			t.Errorf("entry = %+v, want %+v", e, reply)
		}
		if !e.OccurredAt.Equal(occurred) {
			t.Errorf("occurred_at = %s, want %s: when it happened, not when it arrived", e.OccurredAt, occurred)
		}
		if e.ReadAt != nil || page.Unread != 1 {
			t.Errorf("a new entry: read_at %v, unread %d; want unread", e.ReadAt, page.Unread)
		}
	}
}

// Two replicas taking the same event at once - a redelivery racing the
// original - still store it once.
func TestConcurrentDeliveriesOfOneEventStoreItOnce(t *testing.T) {
	s, _ := newStore(t)
	alice := uuid.New()
	event := uuid.New()

	var wg sync.WaitGroup
	results := make(chan int, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := s.Deliver(context.Background(), event, []uuid.UUID{alice}, reply, time.Now())
			if err != nil {
				t.Errorf("Deliver: %v", err)
			}
			results <- n
		}()
	}
	wg.Wait()
	close(results)

	total := 0
	for n := range results {
		total += n
	}
	if total != 1 {
		t.Errorf("stored %d time(s) in all, want once", total)
	}
	if got := len(list(t, s, alice).Entries); got != 1 {
		t.Errorf("inbox holds %d, want 1", got)
	}
}

// A forgotten actor - its token deleted - is sent nothing more, and the rest
// of the recipients are not held up by it.
func TestDeliverSkipsAForgottenActor(t *testing.T) {
	s, db := newStore(t)
	alice, gone := uuid.New(), uuid.New()
	if err := db.Exec(`INSERT INTO forgotten_actors (actor_id) VALUES (?)`, gone).Error; err != nil {
		t.Fatalf("forgetting: %v", err)
	}

	if stored := deliver(t, s, reply, alice, gone); stored != 1 {
		t.Errorf("stored %d, want 1: only the actor that still exists", stored)
	}
	if got := len(list(t, s, gone).Entries); got != 0 {
		t.Errorf("the forgotten actor's inbox holds %d, want 0", got)
	}

	// The trigger is the guard behind the filter: a row written directly is
	// refused too.
	err := db.Exec(`INSERT INTO notifications (actor_id, event_id, kind, title, occurred_at)
		VALUES (?, ?, 'k', 't', now())`, gone, uuid.New()).Error
	if err == nil || !strings.Contains(err.Error(), "forgotten") {
		t.Errorf("writing a notification for a forgotten actor directly: %v, want refused", err)
	}
}

// An inbox keeps its newest MaxPerActor; each new arrival pushes the oldest
// out, read or not, and nobody else's inbox is touched.
func TestAnInboxKeepsItsNewestEntries(t *testing.T) {
	s, db := newStore(t)
	alice, bob := uuid.New(), uuid.New()

	// Seeded directly - MaxPerActor deliveries would be slow - and in order,
	// so the IDs rise with age the way deliveries would make them.
	if err := db.Exec(`
		INSERT INTO notifications (actor_id, event_id, kind, title, occurred_at, read_at)
		SELECT ?, gen_random_uuid(), 'k', 'old ' || n, now(), CASE WHEN n % 2 = 0 THEN now() END
		FROM generate_series(1, ?) AS n ORDER BY n`, alice, MaxPerActor).Error; err != nil {
		t.Fatalf("seeding: %v", err)
	}
	deliver(t, s, reply, bob)

	for range 3 {
		deliver(t, s, reply, alice)
	}

	var count int64
	if err := db.Model(&models.Notification{}).Where("actor_id = ?", alice).Count(&count).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if count != MaxPerActor {
		t.Errorf("alice's inbox holds %d, want %d", count, MaxPerActor)
	}
	var oldest []string
	if err := db.Model(&models.Notification{}).Where("actor_id = ?", alice).
		Order("id").Limit(1).Pluck("title", &oldest).Error; err != nil {
		t.Fatalf("reading the oldest: %v", err)
	}
	if len(oldest) != 1 || oldest[0] != "old 4" {
		t.Errorf("oldest kept = %v, want \"old 4\": the three oldest go", oldest)
	}
	if got := len(list(t, s, bob).Entries); got != 1 {
		t.Errorf("bob's inbox holds %d, want 1: trimming is per actor", got)
	}
}

func TestListPagesNewestFirstAndCountsUnread(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice, bob := uuid.New(), uuid.New()
	for i := range 5 {
		deliver(t, s, Notification{Kind: "k", Title: string(rune('a' + i))}, alice)
	}
	deliver(t, s, reply, bob)

	first, err := s.List(ctx, alice, false, 0, 2)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if titles(first) != "e,d" || first.NextBefore == nil || first.Unread != 5 {
		t.Fatalf("first page = %s next %v unread %d; want e,d with a cursor and 5 unread", titles(first), first.NextBefore, first.Unread)
	}
	second, _ := s.List(ctx, alice, false, *first.NextBefore, 2)
	last, _ := s.List(ctx, alice, false, *second.NextBefore, 2)
	if titles(second) != "c,b" || titles(last) != "a" || last.NextBefore != nil {
		t.Errorf("pages = %s / %s (next %v); want c,b / a and no further cursor", titles(second), titles(last), last.NextBefore)
	}

	// Read two; the unread view and the count follow.
	for _, e := range first.Entries {
		if _, found, err := s.MarkRead(ctx, alice, e.ID); !found || err != nil {
			t.Fatalf("MarkRead(%d) = %v, %v", e.ID, found, err)
		}
	}
	unread, _ := s.List(ctx, alice, true, 0, 10)
	if titles(unread) != "c,b,a" || unread.Unread != 3 {
		t.Errorf("unread view = %s (%d unread), want c,b,a (3)", titles(unread), unread.Unread)
	}
}

func titles(p Page) string {
	out := make([]string, 0, len(p.Entries))
	for _, e := range p.Entries {
		out = append(out, e.Title)
	}
	return strings.Join(out, ",")
}

func TestMarkingRead(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice, bob := uuid.New(), uuid.New()
	deliver(t, s, reply, alice)
	deliver(t, s, reply, alice)
	theirs := list(t, s, alice).Entries

	// Someone else's notification is as good as missing.
	if _, found, err := s.MarkRead(ctx, bob, theirs[0].ID); found || err != nil {
		t.Errorf("bob marking alice's = %v, %v; want not found", found, err)
	}
	if _, found, err := s.MarkRead(ctx, alice, 1<<40); found || err != nil {
		t.Errorf("a notification that does not exist = %v, %v; want not found", found, err)
	}

	// Marking twice keeps the first time.
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return first }
	state, found, _ := s.MarkRead(ctx, alice, theirs[0].ID)
	if !found || state.Unread != 1 {
		t.Fatalf("alice marking her own = %+v, %v; want found, 1 left unread", state, found)
	}
	s.now = func() time.Time { return first.Add(time.Hour) }
	_, _, _ = s.MarkRead(ctx, alice, theirs[0].ID)
	if got := list(t, s, alice).Entries[0].ReadAt; got == nil || !got.Equal(first) {
		t.Errorf("read_at = %v, want the first time it was read, %s", got, first)
	}

	if state, err := s.MarkAllRead(ctx, alice); state.Unread != 0 || err != nil {
		t.Errorf("MarkAllRead = %+v, %v; want nothing left unread", state, err)
	}
	if page := list(t, s, alice); page.Unread != 0 {
		t.Errorf("%d unread after marking all read", page.Unread)
	}
}

// What has been read for longer than ReadRetention goes; what is unread, or
// read recently, stays however old it is.
func TestSweepRemovesOnlyWhatWasReadLongAgo(t *testing.T) {
	s, db := newStore(t)
	alice := uuid.New()
	now := time.Now()
	for _, row := range []struct {
		title  string
		readAt *time.Time
	}{
		{"read long ago", ptr(now.Add(-ReadRetention - time.Hour))},
		{"read recently", ptr(now.Add(-ReadRetention + time.Hour))},
		{"never read", nil},
	} {
		if err := db.Exec(`INSERT INTO notifications (actor_id, event_id, kind, title, occurred_at, read_at)
			VALUES (?, ?, 'k', ?, ?, ?)`, alice, uuid.New(), row.title, now.Add(-90*24*time.Hour), row.readAt).Error; err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}

	n, err := s.Sweep(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1, nil", n, err)
	}
	if got := titles(list(t, s, alice)); got != "never read,read recently" {
		t.Errorf("left = %s, want the unread and the recently read", got)
	}
}

func ptr(t time.Time) *time.Time { return &t }

// RunSweeper sweeps at once, not only after its first interval.
func TestRunSweeperSweepsStraightAway(t *testing.T) {
	s, db := newStore(t)
	if err := db.Exec(`INSERT INTO notifications (actor_id, event_id, kind, title, occurred_at, read_at)
		VALUES (?, ?, 'k', 't', now(), ?)`, uuid.New(), uuid.New(), time.Now().Add(-ReadRetention-time.Hour)).Error; err != nil {
		t.Fatalf("seeding: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunSweeper(ctx, time.Hour)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int64
		db.Model(&models.Notification{}).Count(&n)
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweeper did not sweep on starting")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestReceiveStoresABrokerEvent(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice := uuid.New()
	occurred := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	event := &eventsv1.NotificationEvent{
		EventId:      uuid.NewString(),
		RecipientIds: []string{alice.String()},
		Notification: &eventsv1.Notification{Kind: reply.Kind, Title: reply.Title, Body: reply.Body, Link: reply.Link},
		OccurredAt:   timestamppb.New(occurred),
	}
	for range 2 { // and again, as a redelivery
		if err := s.Receive(ctx, event); err != nil {
			t.Fatalf("Receive: %v", err)
		}
	}
	page := list(t, s, alice)
	if len(page.Entries) != 1 || !page.Entries[0].OccurredAt.Equal(occurred) {
		t.Errorf("inbox = %+v, want the event once, as it occurred", page.Entries)
	}

	for name, bad := range map[string]*eventsv1.NotificationEvent{
		"event id":  {EventId: "nope", RecipientIds: []string{alice.String()}, Notification: event.Notification},
		"recipient": {EventId: uuid.NewString(), RecipientIds: []string{"nope"}, Notification: event.Notification},
		"text":      {EventId: uuid.NewString(), RecipientIds: []string{alice.String()}},
	} {
		if err := s.Receive(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("a bad %s: %v, want ErrInvalid", name, err)
		}
	}
}

// What is stored is then pushed, on the actor's topic, as the entry a client
// would read over REST - id included, so it can be marked read.
func TestDeliverPushesWhatItStored(t *testing.T) {
	db := testdb.New(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	hub := realtime.NewHub(rdb, "test:inbox")
	s := New(db, hub)

	ctx := context.Background()
	sub := rdb.Subscribe(ctx, "test:inbox")
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribing: %v", err)
	}

	alice := uuid.New()
	event := uuid.New()
	if _, err := s.Deliver(ctx, event, []uuid.UUID{alice}, reply, time.Now()); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	select {
	case msg := <-sub.Channel():
		var env struct {
			Topics []string `json:"topics"`
			Frame  struct {
				Type string  `json:"type"`
				Data Arrival `json:"data"`
			} `json:"frame"`
		}
		if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
			t.Fatalf("decoding the push: %v", err)
		}
		stored := list(t, s, alice).Entries[0]
		if len(env.Topics) != 1 || env.Topics[0] != "actor:"+alice.String() {
			t.Errorf("pushed to %v, want alice's topic", env.Topics)
		}
		got := env.Frame.Data
		if env.Frame.Type != "notification" || got.Notification.ID != stored.ID || got.Notification.Title != reply.Title {
			t.Errorf("pushed %+v, want the stored entry %+v", env.Frame, stored)
		}
		if got.Unread != 1 || got.Version != 1 {
			t.Errorf("pushed state %+v, want 1 unread at version 1", got.State)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was pushed")
	}

	// A redelivery stores nothing, so pushes nothing.
	if _, err := s.Deliver(ctx, event, []uuid.UUID{alice}, reply, time.Now()); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	select {
	case msg := <-sub.Channel():
		t.Errorf("a redelivery pushed %s", msg.Payload)
	case <-time.After(200 * time.Millisecond):
	}
}
