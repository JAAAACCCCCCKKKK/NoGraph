package outbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/testdb"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// published is one message a fakePublisher was asked to send.
type published struct {
	id   string
	key  string
	body []byte
}

// fakePublisher stands in for the broker. fail, when set, decides whether
// the n-th publish (counting from 1, failures included) is refused.
type fakePublisher struct {
	mu    sync.Mutex
	calls int
	sent  []published
	fail  func(call int) error
	delay time.Duration
}

func (p *fakePublisher) Publish(_ context.Context, id, key string, body []byte) error {
	if p.delay > 0 {
		time.Sleep(p.delay)
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls++
	if p.fail != nil {
		if err := p.fail(p.calls); err != nil {
			return err
		}
	}
	p.sent = append(p.sent, published{id: id, key: key, body: body})
	return nil
}

func (p *fakePublisher) messages() []published {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]published(nil), p.sent...)
}

// waitFor polls until the publisher has sent n messages.
func (p *fakePublisher) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(p.messages()) >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("publisher sent %d message(s), want %d", len(p.messages()), n)
}

// reply is the notification the tests record unless they need another.
var reply = Notification{Kind: "forum.reply", Title: "Bob replied to Hello", Body: "hi", Link: "/threads/1"}

// record commits one notification for recipient, the way a handler does.
func record(t *testing.T, db *gorm.DB, o *Outbox, recipient uuid.UUID) {
	t.Helper()
	recordAs(t, db, o, reply, recipient)
}

func recordAs(t *testing.T, db *gorm.DB, o *Outbox, n Notification, recipients ...uuid.UUID) {
	t.Helper()
	err := db.Transaction(func(tx *gorm.DB) error { return o.RecordNotification(tx, recipients, n) })
	if err != nil {
		t.Fatalf("recording notification: %v", err)
	}
}

func pending(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&outboxEvent{}).Count(&n).Error; err != nil {
		t.Fatalf("counting the outbox: %v", err)
	}
	return n
}

func decode(t *testing.T, body []byte) *eventsv1.NotificationEvent {
	t.Helper()
	var event eventsv1.NotificationEvent
	if err := proto.Unmarshal(body, &event); err != nil {
		t.Fatalf("payload is not a NotificationEvent: %v", err)
	}
	return &event
}

// run starts the relay and returns a function that stops it and waits for it
// to return.
func run(t *testing.T, o *Outbox) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.Run(ctx)
	}()

	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("Run did not return after its context was cancelled")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// A nil outbox is how "events are not configured" reaches the handlers, so it
// has to be safe to call without a database behind it.
func TestNilOutboxDoesNothing(t *testing.T) {
	var o *Outbox
	if err := o.RecordNotification(nil, []uuid.UUID{uuid.New()}, reply); err != nil {
		t.Errorf("RecordNotification on a nil outbox = %v, want nil", err)
	}
	if err := o.RecordThreadDeleted(nil, uuid.New(), "t", "b"); err != nil {
		t.Errorf("RecordThreadDeleted on a nil outbox = %v, want nil", err)
	}
	o.Wake() // must not panic
}

func TestRecordNotificationNeedsAKindAndSomeoneToTell(t *testing.T) {
	o := New(nil, &fakePublisher{})
	if err := o.RecordNotification(nil, []uuid.UUID{uuid.New()}, Notification{Title: "x"}); err == nil {
		t.Error("a notification with no kind - and so no routing key - was recorded")
	}
	// Nobody to tell is nothing to record, and touches no transaction.
	if err := o.RecordNotification(nil, nil, reply); err != nil {
		t.Errorf("a notification for nobody = %v, want nil", err)
	}
}

// The guarantee the outbox exists for: an event is committed with the change
// it describes, and rolled back with it.
func TestRecordBelongsToTheCallersTransaction(t *testing.T) {
	db := testdb.New(t)
	o := New(db, &fakePublisher{})

	rollback := errors.New("the change failed")
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := o.RecordNotification(tx, []uuid.UUID{uuid.New()}, reply); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("transaction = %v, want the rollback", err)
	}
	if n := pending(t, db); n != 0 {
		t.Fatalf("%d event(s) survived a rolled-back transaction", n)
	}

	record(t, db, o, uuid.New())
	if n := pending(t, db); n != 1 {
		t.Fatalf("%d event(s) after a committed transaction, want 1", n)
	}
}

func TestRelayPublishesEachEventAndClearsIt(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{}
	o := New(db, pub)

	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()
	mention := Notification{Kind: "forum.mention", Title: "You were mentioned", Link: "/threads/2"}
	recordAs(t, db, o, reply, alice)
	recordAs(t, db, o, mention, bob, carol)

	n, err := o.relayBatch(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("relayBatch = %d, %v; want 2, nil", n, err)
	}
	if left := pending(t, db); left != 0 {
		t.Errorf("%d event(s) left in the outbox after a clean pass", left)
	}

	sent := pub.messages()
	if len(sent) != 2 {
		t.Fatalf("published %d message(s), want 2", len(sent))
	}
	want := map[string]struct {
		n          Notification
		recipients []string
	}{
		"notification.forum.reply":   {reply, []string{alice.String()}},
		"notification.forum.mention": {mention, []string{bob.String(), carol.String()}},
	}
	for _, msg := range sent {
		w, known := want[msg.key]
		if !known {
			t.Errorf("unexpected routing key %q", msg.key)
			continue
		}
		event := decode(t, msg.body)
		if event.GetEventId() != msg.id {
			t.Errorf("%s: message id %q, event id %q; they must match", msg.key, msg.id, event.GetEventId())
		}
		if _, err := uuid.Parse(event.GetEventId()); err != nil {
			t.Errorf("%s has event id %q: %v", msg.key, event.GetEventId(), err)
		}
		got := event.GetNotification()
		if got.GetKind() != w.n.Kind || got.GetTitle() != w.n.Title || got.GetBody() != w.n.Body || got.GetLink() != w.n.Link {
			t.Errorf("%s carried %v, want %+v", msg.key, got, w.n)
		}
		if ids := event.GetRecipientIds(); strings.Join(ids, ",") != strings.Join(w.recipients, ",") {
			t.Errorf("%s recipients = %v, want %v", msg.key, ids, w.recipients)
		}
		if age := time.Since(event.GetOccurredAt().AsTime()); age < 0 || age > time.Minute {
			t.Errorf("%s occurred_at is %s old", msg.key, age)
		}
	}
}

// A failed publish must cost nothing but time: what the broker took is
// cleared, what it did not take stays and goes out on a later pass.
func TestRelayKeepsWhatTheBrokerDidNotConfirm(t *testing.T) {
	db := testdb.New(t)
	down := errors.New("broker unreachable")
	pub := &fakePublisher{fail: func(call int) error {
		if call == 2 {
			return down
		}
		return nil
	}}
	o := New(db, pub)
	for range 3 {
		record(t, db, o, uuid.New())
	}
	publishedBefore := testutil.ToFloat64(metrics.OutboxPublished)
	failuresBefore := testutil.ToFloat64(metrics.OutboxPublishFailures)

	n, err := o.relayBatch(context.Background())
	if n != 1 || !errors.Is(err, down) {
		t.Fatalf("relayBatch = %d, %v; want 1 and the publish error", n, err)
	}
	if left := pending(t, db); left != 2 {
		t.Fatalf("%d event(s) left, want the 2 that were not confirmed", left)
	}

	if err := o.drain(context.Background()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if left := pending(t, db); left != 0 {
		t.Errorf("%d event(s) left after the broker recovered", left)
	}

	seen := map[string]bool{}
	for _, msg := range pub.messages() {
		seen[decode(t, msg.body).GetEventId()] = true
	}
	if len(seen) != 3 {
		t.Errorf("%d distinct event(s) were published, want all 3", len(seen))
	}

	if got := testutil.ToFloat64(metrics.OutboxPublished) - publishedBefore; got != 3 {
		t.Errorf("published counted %v, want 3", got)
	}
	if got := testutil.ToFloat64(metrics.OutboxPublishFailures) - failuresBefore; got != 1 {
		t.Errorf("failures counted %v, want 1", got)
	}
}

func TestDrainEmptiesAnOutboxLargerThanOneBatch(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{}
	o := New(db, pub)

	total := batchSize + 7
	rows := make([]outboxEvent, total)
	for i := range rows {
		rows[i] = outboxEvent{ID: uuid.New(), RoutingKey: "notification.forum.reply", Payload: []byte{1}}
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seeding the outbox: %v", err)
	}

	if err := o.drain(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if got := len(pub.messages()); got != total {
		t.Errorf("published %d message(s), want %d", got, total)
	}
	if left := pending(t, db); left != 0 {
		t.Errorf("%d event(s) left after draining", left)
	}
}

// Every forum replica runs a relay over the same table. Two of them passing at
// once must share the work, not double it.
func TestConcurrentRelaysDoNotSendTheSameEventTwice(t *testing.T) {
	db := testdb.New(t)
	// Slow enough that the second relay starts while the first still holds
	// its rows locked.
	pub := &fakePublisher{delay: 2 * time.Millisecond}
	first, second := New(db, pub), New(db, pub)

	const total = 40
	for range total {
		record(t, db, first, uuid.New())
	}

	var wg sync.WaitGroup
	for _, o := range []*Outbox{first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := o.drain(context.Background()); err != nil {
				t.Errorf("drain: %v", err)
			}
		}()
	}
	wg.Wait()

	// The relay that found every row locked saw an empty outbox and stopped;
	// one more pass picks up anything it skipped.
	if err := first.drain(context.Background()); err != nil {
		t.Fatalf("final drain: %v", err)
	}

	seen := map[string]int{}
	for _, msg := range pub.messages() {
		seen[decode(t, msg.body).GetEventId()]++
	}
	if len(seen) != total {
		t.Errorf("%d distinct event(s) published, want %d", len(seen), total)
	}
	for id, times := range seen {
		if times != 1 {
			t.Errorf("event %s was published %d times", id, times)
		}
	}
}

func TestRunSendsAnEventAsSoonAsItIsWoken(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{}
	o := New(db, pub)
	// Long enough that only Wake can explain a publish.
	o.pollEvery = time.Hour
	run(t, o)

	record(t, db, o, uuid.New())
	o.Wake()
	o.Wake() // a second wake-up while one is pending must not block

	pub.waitFor(t, 1)
}

// The poll is what recovers from a broker outage: nothing wakes the relay
// when the broker comes back.
func TestRunRetriesOnItsOwnAfterAFailure(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{fail: func(call int) error {
		if call <= 2 {
			return errors.New("broker unreachable")
		}
		return nil
	}}
	o := New(db, pub)
	o.pollEvery = 10 * time.Millisecond

	record(t, db, o, uuid.New())
	run(t, o)

	pub.waitFor(t, 1)
	if left := pending(t, db); left != 0 {
		// The delete commits just after the publish returns.
		time.Sleep(100 * time.Millisecond)
		if left = pending(t, db); left != 0 {
			t.Errorf("%d event(s) left after the relay recovered", left)
		}
	}
}

// An event recorded by a request that finished during shutdown has nobody
// left to wake the relay for it, so Run sends it on the way out.
func TestRunMakesALastPassWhenStopped(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{}
	o := New(db, pub)
	o.pollEvery = time.Hour

	// Sent by the pass Run makes as it starts. Nothing wakes the relay after
	// that, and it polls hourly, so only the last pass can send the second.
	record(t, db, o, uuid.New())
	stop := run(t, o)
	pub.waitFor(t, 1)

	record(t, db, o, uuid.New()) // deliberately not woken
	stop()

	if got := len(pub.messages()); got != 2 {
		t.Errorf("published %d message(s), want the second sent by the last pass", got)
	}
	if left := pending(t, db); left != 0 {
		t.Errorf("%d event(s) left in the outbox at shutdown", left)
	}
}

// With the broker gone at shutdown the last pass must give up, leaving the
// event for the next start.
func TestRunStopsWithTheBrokerDown(t *testing.T) {
	db := testdb.New(t)
	pub := &fakePublisher{fail: func(int) error { return errors.New("broker unreachable") }}
	o := New(db, pub)
	o.pollEvery = time.Hour

	record(t, db, o, uuid.New())
	stop := run(t, o)
	stop()

	if left := pending(t, db); left != 1 {
		t.Errorf("%d event(s) in the outbox, want the unsent one kept", left)
	}
}

// Stopping does not cut a pass off halfway. Torn, its transaction would roll
// back: the event it had sent would go out again, or, while Postgres had not
// yet noticed the abandoned transaction, its row lock would make the last
// pass skip the row and leave it behind. Instead the pass sends nothing more,
// commits what it sent, and the last pass sends the rest.
func TestStoppingLetsThePassInProgressFinish(t *testing.T) {
	db := testdb.New(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	pub := &fakePublisher{fail: func(call int) error {
		if call == 1 {
			close(entered)
			<-release
		}
		return nil
	}}
	o := New(db, pub)
	o.pollEvery = time.Hour

	record(t, db, o, uuid.New())
	record(t, db, o, uuid.New())
	stop := run(t, o)
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay never started publishing")
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Run returned while a publish was still in progress")
	case <-time.After(100 * time.Millisecond):
	}
	unblock.Do(func() { close(release) })
	<-stopped

	sent := pub.messages()
	if len(sent) != 2 || string(sent[0].body) == string(sent[1].body) {
		t.Errorf("published %d message(s), want each of the two events once", len(sent))
	}
	if left := pending(t, db); left != 0 {
		t.Errorf("%d event(s) left in the outbox at shutdown", left)
	}
}

// outlive's context ends grace after its parent does, not with it, and at
// once when released.
func TestOutliveEndsGraceAfterItsParent(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, release := outlive(parent, 100*time.Millisecond)
	defer release()

	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("it ended with its parent, want the grace first")
	case <-time.After(30 * time.Millisecond):
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("it had not ended long after the grace ran out")
	}

	ctx, release = outlive(context.Background(), time.Hour)
	release()
	if ctx.Err() == nil {
		t.Error("release did not end it")
	}
}
