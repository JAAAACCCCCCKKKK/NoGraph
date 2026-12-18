package events

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestForgetDeletedTokensActsOnDeletionAlone(t *testing.T) {
	token := uuid.New()
	cases := []struct {
		name  string
		event *eventsv1.TokenEvent
		// forgets is whether forget must be called, with token.
		forgets bool
		// unprocessable is whether the error must wrap ErrUnprocessable.
		unprocessable bool
	}{
		{"deleted", &eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, TokenId: token.String()}, true, false},
		{"suspended", &eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_SUSPENDED, TokenId: token.String()}, false, false},
		{"revoked", &eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, TokenId: token.String()}, false, false},
		{"a type newer than this build", &eventsv1.TokenEvent{Type: eventsv1.TokenEventType(99), TokenId: token.String()}, false, false},
		{"malformed token id", &eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, TokenId: "nope"}, false, true},
		// nil stands for a body that is not a token event at all.
		{"not a token event", nil, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte{0xff}
			if tc.event != nil {
				body = marshal(t, tc.event)
			}
			var forgot []uuid.UUID
			err := ForgetDeletedTokens(func(_ context.Context, id uuid.UUID) error {
				forgot = append(forgot, id)
				return nil
			})(context.Background(), body)

			if tc.unprocessable {
				if !errors.Is(err, ErrUnprocessable) {
					t.Errorf("err = %v, want ErrUnprocessable", err)
				}
			} else if err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if tc.forgets && (len(forgot) != 1 || forgot[0] != token) {
				t.Errorf("forgot %v, want [%s]", forgot, token)
			}
			if !tc.forgets && len(forgot) != 0 {
				t.Errorf("forgot %v, want nothing", forgot)
			}
		})
	}

	t.Run("a failure to forget is returned for a retry", func(t *testing.T) {
		boom := errors.New("database is down")
		err := ForgetDeletedTokens(func(context.Context, uuid.UUID) error { return boom })(context.Background(),
			marshal(t, &eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, TokenId: token.String()}))
		if !errors.Is(err, boom) || errors.Is(err, ErrUnprocessable) {
			t.Errorf("err = %v, want the failure itself, retryable", err)
		}
	})
}

func TestNewWorkerRejectsBadConfiguration(t *testing.T) {
	handle := func(context.Context, []byte) error { return nil }
	if _, err := NewWorker("not-a-url", DeletedTokens("q"), handle); err == nil {
		t.Error("a malformed URL was accepted")
	}
	for _, sub := range []Subscription{
		DeletedTokens(""),
		{Queue: "q", Key: "k"},
		{Queue: "q", Exchange: "x"},
	} {
		if _, err := NewWorker("amqp://guest:guest@127.0.0.1:5672/", sub, handle); err == nil {
			t.Errorf("an incomplete subscription %+v was accepted", sub)
		}
	}
}

func TestSubscriptionsNameTheContract(t *testing.T) {
	if got, want := DeletedTokens("q"), (Subscription{Queue: "q", Exchange: "nograph.auth", Key: "token.deleted"}); got != want {
		t.Errorf("DeletedTokens = %+v, want %+v", got, want)
	}
	if got, want := Notifications("q"), (Subscription{Queue: "q", Exchange: "nograph.forum", Key: "notification.#"}); got != want {
		t.Errorf("Notifications = %+v, want %+v", got, want)
	}
	if got, want := DeletedThreads("q"), (Subscription{Queue: "q", Exchange: "nograph.forum", Key: "thread.deleted"}); got != want {
		t.Errorf("DeletedThreads = %+v, want %+v", got, want)
	}
}

func TestDetachDeletedThreadsDecodesAndClassifiesFailures(t *testing.T) {
	at := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	event := &eventsv1.ThreadDeletedEvent{
		EventId: uuid.NewString(), ThreadId: uuid.NewString(), Title: "Hello",
		BoardSlug: "general", OccurredAt: timestamppb.New(at),
	}

	var got DeletedThread
	handle := DetachDeletedThreads(func(_ context.Context, d DeletedThread) error {
		got = d
		return nil
	})
	if err := handle(context.Background(), marshal(t, event)); err != nil {
		t.Fatalf("handling a good event: %v", err)
	}
	if got.EventID.String() != event.GetEventId() || got.ThreadID.String() != event.GetThreadId() ||
		got.Title != "Hello" || !got.OccurredAt.Equal(at) {
		t.Errorf("handed on %+v, want the event's ids, title and time", got)
	}

	unprocessable := map[string][]byte{
		"a body that is not a thread event": {0xff},
		"a malformed event id":              marshal(t, &eventsv1.ThreadDeletedEvent{EventId: "x", ThreadId: uuid.NewString()}),
		"a malformed thread id":             marshal(t, &eventsv1.ThreadDeletedEvent{EventId: uuid.NewString(), ThreadId: "x"}),
	}
	for name, body := range unprocessable {
		if err := handle(context.Background(), body); !errors.Is(err, ErrUnprocessable) {
			t.Errorf("%s: err = %v, want ErrUnprocessable", name, err)
		}
	}

	boom := errors.New("database is down")
	fail := DetachDeletedThreads(func(context.Context, DeletedThread) error { return boom })
	if err := fail(context.Background(), marshal(t, event)); !errors.Is(err, boom) || errors.Is(err, ErrUnprocessable) {
		t.Errorf("a failure to detach: err = %v, want it, retryable", err)
	}
}

func TestStoreNotificationsDecodesAndClassifiesFailures(t *testing.T) {
	errInvalid := errors.New("out of bounds")
	event := &eventsv1.NotificationEvent{
		EventId: uuid.NewString(), RecipientIds: []string{uuid.NewString()},
		Notification: &eventsv1.Notification{Kind: "forum.reply", Title: "hi"},
	}

	var got *eventsv1.NotificationEvent
	handle := StoreNotifications(func(_ context.Context, e *eventsv1.NotificationEvent) error {
		got = e
		return nil
	}, errInvalid)
	if err := handle(context.Background(), marshal(t, event)); err != nil {
		t.Fatalf("storing a good event: %v", err)
	}
	if !proto.Equal(got, event) {
		t.Errorf("stored %v, want %v", got, event)
	}

	if err := handle(context.Background(), []byte{0xff}); !errors.Is(err, ErrUnprocessable) {
		t.Errorf("a body that is not a notification event: err = %v, want ErrUnprocessable", err)
	}

	refuse := StoreNotifications(func(context.Context, *eventsv1.NotificationEvent) error {
		return fmt.Errorf("title: %w", errInvalid)
	}, errInvalid)
	if err := refuse(context.Background(), marshal(t, event)); !errors.Is(err, ErrUnprocessable) {
		t.Errorf("an invalid event: err = %v, want ErrUnprocessable", err)
	}

	boom := errors.New("database is down")
	fail := StoreNotifications(func(context.Context, *eventsv1.NotificationEvent) error { return boom }, errInvalid)
	if err := fail(context.Background(), marshal(t, event)); !errors.Is(err, boom) || errors.Is(err, ErrUnprocessable) {
		t.Errorf("a failure to store: err = %v, want it, retryable", err)
	}
}

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	return b
}

func TestRetryAfterGrowsToACeiling(t *testing.T) {
	w := &Worker{retryDelay: time.Second, retryCeiling: time.Minute}
	for failures, want := range map[int]time.Duration{
		0: time.Second, 1: 2 * time.Second, 3: 8 * time.Second, 5: 32 * time.Second,
		6: time.Minute, 19: time.Minute, 1 << 20: time.Minute,
	} {
		if got := w.retryAfter(failures); got != want {
			t.Errorf("retryAfter(%d) = %s, want %s", failures, got, want)
		}
	}
}

func TestPriorDeliveriesReadsEitherBrokersCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers amqp.Table
		want    int
	}{
		{"a first delivery", nil, 0},
		{"RabbitMQ 4", amqp.Table{"x-acquired-count": int64(3)}, 3},
		{"RabbitMQ 4, with failures counted too", amqp.Table{"x-acquired-count": int64(5), "x-delivery-count": int64(2)}, 5},
		{"RabbitMQ 3", amqp.Table{"x-delivery-count": int32(4)}, 4},
		{"a plain int", amqp.Table{"x-acquired-count": 6}, 6},
		{"not a number", amqp.Table{"x-acquired-count": "7"}, 0},
	} {
		if got := priorDeliveries(amqp.Delivery{Headers: tc.headers}); got != tc.want {
			t.Errorf("%s: %v read as %d, want %d", tc.name, tc.headers, got, tc.want)
		}
	}
}

// settlement records how process settled a delivery.
type settlement struct {
	mu      sync.Mutex
	acked   int
	nacked  int
	requeue []bool
}

func (s *settlement) Ack(uint64, bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acked++
	return nil
}

func (s *settlement) Nack(_ uint64, _ bool, requeue bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nacked++
	s.requeue = append(s.requeue, requeue)
	return nil
}

func (s *settlement) Reject(tag uint64, requeue bool) error { return s.Nack(tag, false, requeue) }

func (s *settlement) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("acked %d, nacked %d (requeue %v)", s.acked, s.nacked, s.requeue)
}

func deletedEvent(t *testing.T, token string) []byte {
	t.Helper()
	body, err := proto.Marshal(&eventsv1.TokenEvent{
		EventId: uuid.NewString(), Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED,
		TokenId: token, OccurredAt: timestamppb.Now(),
	})
	if err != nil {
		t.Fatalf("encoding event: %v", err)
	}
	return body
}

// process is where an event's fate is decided, so each outcome is checked
// here against a stand-in for the broker's side of the channel.
func TestProcessSettlesEachOutcome(t *testing.T) {
	boom := errors.New("database is down")
	cases := []struct {
		name    string
		body    []byte
		headers amqp.Table
		result  error
		want    string
		outcome string
	}{
		{"done", deletedEvent(t, uuid.NewString()), nil, nil,
			"acked 1, nacked 0 (requeue [])", "acked"},
		{"failed, so handed back after a pause", deletedEvent(t, uuid.NewString()), nil, boom,
			"acked 0, nacked 1 (requeue [true])", "retried"},
		{"failed again short of the limit, so handed back",
			deletedEvent(t, uuid.NewString()), amqp.Table{"x-acquired-count": int64(deliveryLimit - 2)}, boom,
			"acked 0, nacked 1 (requeue [true])", "retried"},
		{"failed at the limit, so dead-lettered",
			deletedEvent(t, uuid.NewString()), amqp.Table{"x-acquired-count": int64(deliveryLimit - 1)}, boom,
			"acked 0, nacked 1 (requeue [false])", "dead_lettered"},
		{"done at the limit, so acknowledged",
			deletedEvent(t, uuid.NewString()), amqp.Table{"x-acquired-count": int64(deliveryLimit - 1)}, nil,
			"acked 1, nacked 0 (requeue [])", "acked"},
		{"never going to work, so dead-lettered", deletedEvent(t, uuid.NewString()), nil, fmt.Errorf("%w: no", ErrUnprocessable),
			"acked 0, nacked 1 (requeue [false])", "dead_lettered"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := NewWorker("amqp://guest:guest@127.0.0.1:5672/", DeletedTokens("q"),
				func(context.Context, []byte) error { return tc.result })
			if err != nil {
				t.Fatalf("NewWorker: %v", err)
			}
			// Near the limit the pause has doubled many times; capped here so
			// it stays a pause and not a minute.
			w.retryDelay, w.retryCeiling = time.Millisecond, 10*time.Millisecond

			before := outcomes("q")
			s := &settlement{}
			w.process(context.Background(), amqp.Delivery{Acknowledger: s, DeliveryTag: 1, Body: tc.body, Headers: tc.headers})
			if got := s.String(); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
			after := outcomes("q")
			for outcome := range after {
				want := 0.0
				if outcome == tc.outcome {
					want = 1
				}
				if got := after[outcome] - before[outcome]; got != want {
					t.Errorf("%s counted %v times, want %v", outcome, got, want)
				}
			}
		})
	}
}

// outcomes reads how many messages from queue each outcome has counted.
func outcomes(queue string) map[string]float64 {
	got := map[string]float64{}
	for _, outcome := range []string{"acked", "retried", "dead_lettered"} {
		got[outcome] = testutil.ToFloat64(metrics.AMQPMessages.WithLabelValues(queue, outcome))
	}
	return got
}

// Shutting down mid-event must neither acknowledge it, which would lose it,
// nor hand it back as a failure, which would count toward dead-lettering it:
// the event is left for the closing connection to return.
func TestProcessLeavesAnEventUnsettledOnShutdown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
		delay  time.Duration
	}{
		{"interrupted work", context.Canceled, time.Millisecond},
		{"interrupted pause before handing back", errors.New("database is down"), time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			w, err := NewWorker("amqp://guest:guest@127.0.0.1:5672/", DeletedTokens("q"),
				func(context.Context, []byte) error {
					if errors.Is(tc.result, context.Canceled) {
						cancel()
					}
					return tc.result
				})
			if err != nil {
				t.Fatalf("NewWorker: %v", err)
			}
			w.retryDelay = tc.delay
			if !errors.Is(tc.result, context.Canceled) {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			defer cancel()

			before := outcomes("q")
			s := &settlement{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.process(ctx, amqp.Delivery{Acknowledger: s, DeliveryTag: 1, Body: deletedEvent(t, uuid.NewString())})
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("process did not return after shutdown began")
			}
			if got, want := s.String(), "acked 0, nacked 0 (requeue [])"; got != want {
				t.Errorf("%s, want %s", got, want)
			}
			if after := outcomes("q"); !maps.Equal(after, before) {
				t.Errorf("an unsettled message was counted: %v, then %v", before, after)
			}
		})
	}
}

func TestWorkerRunKeepsRetryingAnUnreachableBrokerUntilStopped(t *testing.T) {
	w, err := NewWorker("amqp://guest:guest@127.0.0.1:1/", DeletedTokens("q"), func(context.Context, []byte) error {
		t.Error("an event arrived from a broker that does not exist")
		return nil
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	w.backoff = 5 * time.Millisecond
	metrics.AMQPConsumerUp.WithLabelValues("q").Set(1) // whatever an earlier test left

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	select {
	case <-done:
		t.Fatal("Run gave up on an unreachable broker")
	case <-time.After(300 * time.Millisecond):
	}
	if got := testutil.ToFloat64(metrics.AMQPConsumerUp.WithLabelValues("q")); got != 0 {
		t.Errorf("a worker that never subscribed reports up = %v, want 0", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// ---- against a real broker ---------------------------------------------

// working starts a worker on a queue of the test's own and returns once it
// is consuming, along with a channel that reports each later start.
func working(t *testing.T, url, queue string, handle WorkHandler) <-chan *amqp.Connection {
	t.Helper()
	return workingOn(t, url, DeletedTokens(queue), handle)
}

// workingOn is working for any subscription.
func workingOn(t *testing.T, url string, sub Subscription, handle WorkHandler) <-chan *amqp.Connection {
	t.Helper()

	w, err := NewWorker(url, sub, handle)
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	w.backoff = 10 * time.Millisecond
	w.retryDelay = 10 * time.Millisecond
	w.retryCeiling = 20 * time.Millisecond
	subscribed := make(chan *amqp.Connection, 8)
	w.subscribed = func(conn *amqp.Connection) { subscribed <- conn }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
	})
	return subscribed
}

// A worker is reported up while it is consuming, and down once it has stopped.
func TestWorkerReportsWhetherItIsConsuming(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	up := metrics.AMQPConsumerUp.WithLabelValues(queue)

	w, err := NewWorker(url, DeletedTokens(queue), func(context.Context, []byte) error { return nil })
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	w.backoff = 10 * time.Millisecond
	subscribed := make(chan *amqp.Connection, 8)
	w.subscribed = func(conn *amqp.Connection) { subscribed <- conn }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	defer cancel()

	conn := awaitSubscription(t, subscribed)
	if got := testutil.ToFloat64(up); got != 1 {
		t.Errorf("a consuming worker reports up = %v, want 1", got)
	}

	// Lost and found again, as across a broker restart.
	_ = conn.Close()
	awaitSubscription(t, subscribed)
	if got := testutil.ToFloat64(up); got != 1 {
		t.Errorf("a worker consuming again reports up = %v, want 1", got)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	if got := testutil.ToFloat64(up); got != 0 {
		t.Errorf("a stopped worker reports up = %v, want 0", got)
	}
}

// testQueue names a queue for one test, and deletes it and its dead-letter
// queue afterwards so that the broker does not fill up with them.
func testQueue(t *testing.T, url string) string {
	t.Helper()
	queue := "test.auth-events." + uuid.NewString()
	t.Cleanup(func() {
		conn, err := amqp.Dial(url)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if ch, err := conn.Channel(); err == nil {
			_, _ = ch.QueueDelete(queue, false, false, false)
			_, _ = ch.QueueDelete(DeadLetterQueue(queue), false, false, false)
		}
	})
	return queue
}

// forgetter is a WorkHandler that fails a set number of times before it
// succeeds, and reports each token it forgot.
type forgetter struct {
	mu       sync.Mutex
	failures int
	forgot   chan uuid.UUID
}

func newForgetter(failures int) *forgetter {
	return &forgetter{failures: failures, forgot: make(chan uuid.UUID, 16)}
}

func (f *forgetter) handle() WorkHandler {
	return ForgetDeletedTokens(func(_ context.Context, id uuid.UUID) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failures > 0 {
			f.failures--
			return errors.New("database is down")
		}
		f.forgot <- id
		return nil
	})
}

func (f *forgetter) next(t *testing.T) uuid.UUID {
	t.Helper()
	select {
	case id := <-f.forgot:
		return id
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was forgotten")
		return uuid.Nil
	}
}

func (f *forgetter) none(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case id := <-f.forgot:
		t.Fatalf("%s was forgotten again", id)
	case <-time.After(within):
	}
}

// The work is done once per service: replicas share the queue, so an event
// goes to one of them, not to each.
func TestWorkersShareTheQueue(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	first, second := newForgetter(0), newForgetter(0)
	awaitSubscription(t, working(t, url, queue, first.handle()))
	awaitSubscription(t, working(t, url, queue, second.handle()))

	token := uuid.New()
	newPublisher(t, url).publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, token)

	select {
	case id := <-first.forgot:
		second.none(t, 300*time.Millisecond)
		if id != token {
			t.Errorf("forgot %s, want %s", id, token)
		}
	case id := <-second.forgot:
		first.none(t, 300*time.Millisecond)
		if id != token {
			t.Errorf("forgot %s, want %s", id, token)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no replica forgot the token")
	}
}

// Only deletion reaches the queue; the other events are for the sockets.
func TestWorkerTakesOnlyDeletions(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	f := newForgetter(0)
	awaitSubscription(t, working(t, url, queue, f.handle()))

	pub := newPublisher(t, url)
	pub.publish(t, "token.revoked", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, uuid.New())
	pub.publish(t, "token.suspended", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_SUSPENDED, uuid.New())
	deleted := uuid.New()
	pub.publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, deleted)

	if got := f.next(t); got != deleted {
		t.Errorf("forgot %s, want only the deleted token %s", got, deleted)
	}
	f.none(t, 300*time.Millisecond)
}

// A failure is retried until the work succeeds, and the event is then gone.
func TestWorkerRetriesAFailureUntilItSucceeds(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	f := newForgetter(3)
	awaitSubscription(t, working(t, url, queue, f.handle()))

	token := uuid.New()
	newPublisher(t, url).publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, token)
	if got := f.next(t); got != token {
		t.Errorf("forgot %s, want %s", got, token)
	}
	f.none(t, 300*time.Millisecond)
}

// An event published while no replica is running waits for one.
func TestAnEventWaitsForAWorker(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)

	// Start and stop a worker, so the queue exists and is bound with nobody
	// consuming it.
	ctx, cancel := context.WithCancel(context.Background())
	w, err := NewWorker(url, DeletedTokens(queue), newForgetter(0).handle())
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	started := make(chan *amqp.Connection, 1)
	w.subscribed = func(conn *amqp.Connection) { started <- conn }
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	awaitSubscription(t, started)
	cancel()
	<-done

	token := uuid.New()
	newPublisher(t, url).publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, token)

	f := newForgetter(0)
	awaitSubscription(t, working(t, url, queue, f.handle()))
	if got := f.next(t); got != token {
		t.Errorf("forgot %s, want %s", got, token)
	}
}

// What can never be processed is set aside in the dead-letter queue rather
// than retried for ever or dropped without trace.
func TestUnprocessableEventsAreDeadLettered(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	f := newForgetter(0)
	awaitSubscription(t, working(t, url, queue, f.handle()))

	pub := newPublisher(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pub.ch.PublishWithContext(ctx, Exchange, "token.deleted", false, false,
		amqp.Publishing{Body: []byte{0xff}}); err != nil {
		t.Fatalf("publishing a malformed body: %v", err)
	}
	if err := pub.ch.PublishWithContext(ctx, Exchange, "token.deleted", false, false,
		amqp.Publishing{Body: deletedEvent(t, "not-a-uuid")}); err != nil {
		t.Fatalf("publishing a malformed token id: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		q, err := pub.ch.QueueDeclarePassive(DeadLetterQueue(queue), true, false, false, false, amqp.Table{
			amqp.QueueTypeArg: amqp.QueueTypeQuorum,
		})
		if err != nil {
			t.Fatalf("inspecting the dead-letter queue: %v", err)
		}
		if q.Messages == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the dead-letter queue holds %d message(s), want 2", q.Messages)
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.none(t, 0)
}

// An event the work keeps failing on is dead-lettered once it has been
// delivered deliveryLimit times, rather than retried for ever. This is the
// test that found RabbitMQ 4 does not count a requeue toward the queue's own
// x-delivery-limit.
func TestAnEventThatKeepsFailingIsDeadLettered(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	f := newForgetter(1 << 30)
	awaitSubscription(t, working(t, url, queue, f.handle()))

	pub := newPublisher(t, url)
	pub.publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, uuid.New())

	// The test worker waits at most 20ms between attempts, so reaching the
	// delivery limit takes well under a second of waiting.
	deadline := time.Now().Add(30 * time.Second)
	for {
		q, err := pub.ch.QueueDeclarePassive(DeadLetterQueue(queue), true, false, false, false, amqp.Table{
			amqp.QueueTypeArg: amqp.QueueTypeQuorum,
		})
		if err != nil {
			t.Fatalf("inspecting the dead-letter queue: %v", err)
		}
		if q.Messages == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after repeated failures the dead-letter queue holds %d message(s), want 1", q.Messages)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestWorkerResumesAfterLosingTheBroker(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)
	f := newForgetter(0)
	subscribed := working(t, url, queue, f.handle())

	_ = awaitSubscription(t, subscribed).Close()
	awaitSubscription(t, subscribed)

	token := uuid.New()
	newPublisher(t, url).publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, token)
	if got := f.next(t); got != token {
		t.Errorf("forgot %s after resuming, want %s", got, token)
	}
}

// Notifications travel on the forum's exchange under "notification.<kind>":
// a worker on Notifications takes every kind, and nothing else published
// there.
func TestNotificationsWorkerTakesEveryKindAndNothingElse(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)

	stored := make(chan *eventsv1.NotificationEvent, 8)
	awaitSubscription(t, workingOn(t, url, Notifications(queue), StoreNotifications(
		func(_ context.Context, e *eventsv1.NotificationEvent) error {
			stored <- e
			return nil
		}, nil)))

	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	publish := func(key string, body []byte) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ch.PublishWithContext(ctx, NotificationsExchange, key, false, false, amqp.Publishing{Body: body}); err != nil {
			t.Fatalf("publishing %s: %v", key, err)
		}
	}

	event := func(kind string) *eventsv1.NotificationEvent {
		return &eventsv1.NotificationEvent{
			EventId: uuid.NewString(), RecipientIds: []string{uuid.NewString()},
			Notification: &eventsv1.Notification{Kind: kind, Title: kind},
		}
	}
	publish("thread.deleted", []byte("not for the inbox"))
	reply, mention := event("forum.reply"), event("forum.mention")
	publish("notification.forum.reply", marshal(t, reply))
	publish("notification.forum.mention", marshal(t, mention))

	for _, want := range []*eventsv1.NotificationEvent{reply, mention} {
		select {
		case got := <-stored:
			if got.GetEventId() != want.GetEventId() {
				t.Errorf("stored %s, want %s", got.GetEventId(), want.GetEventId())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never arrived", want.GetNotification().GetKind())
		}
	}
	select {
	case got := <-stored:
		t.Errorf("stored something else as well: %v", got)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestDeletedThreadsWorkerTakesThreadDeletionsAlone(t *testing.T) {
	url := brokerURL(t)
	queue := testQueue(t, url)

	detached := make(chan DeletedThread, 4)
	awaitSubscription(t, workingOn(t, url, DeletedThreads(queue), DetachDeletedThreads(
		func(_ context.Context, d DeletedThread) error {
			detached <- d
			return nil
		})))

	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	publish := func(key string, body []byte) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ch.PublishWithContext(ctx, NotificationsExchange, key, false, false, amqp.Publishing{Body: body}); err != nil {
			t.Fatalf("publishing %s: %v", key, err)
		}
	}

	publish("notification.forum.reply", []byte("not about a thread going"))
	gone := &eventsv1.ThreadDeletedEvent{EventId: uuid.NewString(), ThreadId: uuid.NewString(), Title: "Hello"}
	publish("thread.deleted", marshal(t, gone))

	select {
	case got := <-detached:
		if got.ThreadID.String() != gone.GetThreadId() {
			t.Errorf("detached %s, want %s", got.ThreadID, gone.GetThreadId())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the thread deletion never arrived")
	}
	select {
	case got := <-detached:
		t.Errorf("took something else as well: %+v", got)
	case <-time.After(300 * time.Millisecond):
	}
}
