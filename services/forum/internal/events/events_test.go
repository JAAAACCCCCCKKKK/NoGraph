package events

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn/authntest"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/realtime"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// amqpEnvVar names a real RabbitMQ for the tests that subscribe to one. They
// skip when it is unset, and CI treats a skip as a failure.
//
//	TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/
const amqpEnvVar = "TEST_AMQP_URL"

func brokerURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv(amqpEnvVar)
	if url == "" {
		t.Skipf("%s is not set; skipping broker-backed test", amqpEnvVar)
	}
	return url
}

// fakeHub records what DropSockets asks of the hub.
type fakeHub struct {
	calls []disconnect
}

type disconnect struct {
	actor uuid.UUID
	cause error
}

func (h *fakeHub) Disconnect(actor uuid.UUID, cause error) int {
	h.calls = append(h.calls, disconnect{actor, cause})
	return 1
}

func TestDropSocketsClosesWithTheCauseTheReverifyWouldGive(t *testing.T) {
	token := uuid.New()
	cases := []struct {
		name  string
		event *eventsv1.TokenEvent
		// want is nil when the hub must not be touched.
		want error
	}{
		{"suspended",
			&eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_SUSPENDED, TokenId: token.String()},
			authn.ErrTokenSuspended},
		{"revoked",
			&eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, TokenId: token.String()},
			authn.ErrTokenSuspended},
		{"deleted",
			&eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, TokenId: token.String()},
			authn.ErrInvalidToken},
		{"unspecified type",
			&eventsv1.TokenEvent{TokenId: token.String()},
			nil},
		{"a type newer than this build",
			&eventsv1.TokenEvent{Type: eventsv1.TokenEventType(99), TokenId: token.String()},
			nil},
		{"malformed token id",
			&eventsv1.TokenEvent{Type: eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, TokenId: "not-a-uuid"},
			nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := &fakeHub{}
			DropSockets(hub)(tc.event)

			if tc.want == nil {
				if len(hub.calls) != 0 {
					t.Fatalf("the hub was asked to disconnect %v", hub.calls)
				}
				return
			}
			if len(hub.calls) != 1 {
				t.Fatalf("the hub was called %d time(s), want 1", len(hub.calls))
			}
			if got := hub.calls[0]; got.actor != token || !errors.Is(got.cause, tc.want) {
				t.Errorf("disconnected %s with %v, want %s with %v", got.actor, got.cause, token, tc.want)
			}
		})
	}
}

func TestNewListenerRejectsAMalformedURL(t *testing.T) {
	if _, err := NewListener("not-a-url", func(*eventsv1.TokenEvent) {}); err == nil {
		t.Fatal("a malformed URL was accepted")
	}
}

func TestDeliverDropsABodyThatIsNotATokenEvent(t *testing.T) {
	handled := 0
	l, err := NewListener("amqp://guest:guest@127.0.0.1:5672/", func(*eventsv1.TokenEvent) { handled++ })
	if err != nil {
		t.Fatalf("NewListener: %v", err)
	}

	dropped := metrics.AMQPMessages.WithLabelValues(listenerConsumer, "dropped")
	delivered := metrics.AMQPMessages.WithLabelValues(listenerConsumer, "handled")
	droppedBefore, deliveredBefore := testutil.ToFloat64(dropped), testutil.ToFloat64(delivered)

	l.deliver([]byte{0xff}) // a varint that never ends
	if handled != 0 {
		t.Fatal("a malformed body reached the handler")
	}

	body, _ := proto.Marshal(&eventsv1.TokenEvent{TokenId: uuid.NewString()})
	l.deliver(body)
	if handled != 1 {
		t.Fatalf("a well-formed body was handled %d time(s), want 1", handled)
	}

	if got := testutil.ToFloat64(dropped) - droppedBefore; got != 1 {
		t.Errorf("dropped counted %v times, want 1", got)
	}
	if got := testutil.ToFloat64(delivered) - deliveredBefore; got != 1 {
		t.Errorf("handled counted %v times, want 1", got)
	}
}

// The broker being away must never be fatal: Run keeps trying, and still
// stops when it is told to.
func TestRunKeepsRetryingAnUnreachableBrokerUntilStopped(t *testing.T) {
	// Nothing listens on port 1.
	l, err := NewListener("amqp://guest:guest@127.0.0.1:1/", func(*eventsv1.TokenEvent) {
		t.Error("an event arrived from a broker that does not exist")
	})
	if err != nil {
		t.Fatalf("NewListener: %v", err)
	}
	l.backoff = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()

	// Long enough for several failed attempts.
	select {
	case <-done:
		t.Fatal("Run gave up on an unreachable broker")
	case <-time.After(300 * time.Millisecond):
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// publisher is a broker connection that publishes token events the way auth
// does.
type publisher struct {
	ch *amqp.Channel
}

func newPublisher(t *testing.T, url string) *publisher {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("connecting to the broker: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the exchange: %v", err)
	}
	return &publisher{ch: ch}
}

func (p *publisher) publish(t *testing.T, key string, kind eventsv1.TokenEventType, token uuid.UUID) {
	t.Helper()
	body, err := proto.Marshal(&eventsv1.TokenEvent{
		EventId: uuid.NewString(), Type: kind, TokenId: token.String(), OccurredAt: timestamppb.Now(),
	})
	if err != nil {
		t.Fatalf("encoding event: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.ch.PublishWithContext(ctx, Exchange, key, false, false, amqp.Publishing{Body: body}); err != nil {
		t.Fatalf("publishing %s: %v", key, err)
	}
}

// listening starts a listener and returns once it is subscribed, along with a
// channel that reports each later (re)subscription's connection.
func listening(t *testing.T, url string, handle Handler) <-chan *amqp.Connection {
	t.Helper()

	l, err := NewListener(url, handle)
	if err != nil {
		t.Fatalf("NewListener: %v", err)
	}
	l.backoff = 10 * time.Millisecond
	subscribed := make(chan *amqp.Connection, 8)
	l.subscribed = func(conn *amqp.Connection) { subscribed <- conn }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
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

func awaitSubscription(t *testing.T, subscribed <-chan *amqp.Connection) *amqp.Connection {
	t.Helper()
	select {
	case conn := <-subscribed:
		return conn
	case <-time.After(10 * time.Second):
		t.Fatal("the listener never subscribed")
		return nil
	}
}

// collector is a Handler that keeps the events about the tokens a test cares
// about. Other tests share the broker, so anything else is ignored.
type collector struct {
	mu     sync.Mutex
	tokens map[string]bool
	got    chan *eventsv1.TokenEvent
}

func newCollector(tokens ...uuid.UUID) *collector {
	c := &collector{tokens: map[string]bool{}, got: make(chan *eventsv1.TokenEvent, 16)}
	for _, token := range tokens {
		c.tokens[token.String()] = true
	}
	return c
}

func (c *collector) handle(event *eventsv1.TokenEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens[event.GetTokenId()] {
		c.got <- event
	}
}

func (c *collector) next(t *testing.T) *eventsv1.TokenEvent {
	t.Helper()
	select {
	case event := <-c.got:
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no event arrived")
		return nil
	}
}

func TestListenerHearsEveryKindOfTokenEvent(t *testing.T) {
	url := brokerURL(t)
	token := uuid.New()
	events := newCollector(token)
	awaitSubscription(t, listening(t, url, events.handle))
	if got := testutil.ToFloat64(metrics.AMQPConsumerUp.WithLabelValues(listenerConsumer)); got != 1 {
		t.Errorf("a subscribed listener reports up = %v, want 1", got)
	}

	pub := newPublisher(t, url)
	for key, kind := range map[string]eventsv1.TokenEventType{
		"token.suspended": eventsv1.TokenEventType_TOKEN_EVENT_TYPE_SUSPENDED,
		"token.revoked":   eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED,
		"token.deleted":   eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED,
	} {
		pub.publish(t, key, kind, token)
		if got := events.next(t); got.GetType() != kind {
			t.Errorf("published %s, heard %v", key, got.GetType())
		}
	}
}

// Every replica holds sockets, so every replica has to hear every event: two
// listeners must each get their own copy rather than share one queue.
func TestEveryListenerHearsTheSameEvent(t *testing.T) {
	url := brokerURL(t)
	token := uuid.New()
	first, second := newCollector(token), newCollector(token)
	awaitSubscription(t, listening(t, url, first.handle))
	awaitSubscription(t, listening(t, url, second.handle))

	newPublisher(t, url).publish(t, "token.revoked", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, token)

	first.next(t)
	second.next(t)
}

func TestListenerResubscribesAfterLosingTheBroker(t *testing.T) {
	url := brokerURL(t)
	token := uuid.New()
	events := newCollector(token)
	subscribed := listening(t, url, events.handle)

	// Drop the connection underneath the listener, as a broker restart
	// would.
	_ = awaitSubscription(t, subscribed).Close()
	awaitSubscription(t, subscribed)

	newPublisher(t, url).publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, token)
	if got := events.next(t); got.GetType() != eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED {
		t.Errorf("heard %v after resubscribing", got.GetType())
	}
}

// The whole point, end to end on this side of the broker: an event published
// the way auth publishes it closes a real open socket, with the code a client
// already understands, while the periodic re-verify is nowhere near due.
func TestATokenEventClosesTheTokensOpenSocket(t *testing.T) {
	url := brokerURL(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := realtime.NewHub(rdb, "test:events")
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("starting hub: %v", err)
	}

	auth := authntest.New()
	alice := auth.Issue("ngp_alice")
	bob := auth.Issue("ngp_bob")
	ts := httptest.NewServer(&realtime.Server{Hub: hub, Verifier: auth, ReverifyEvery: time.Hour})
	t.Cleanup(ts.Close)

	dial := func(token string) *websocket.Conn {
		dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ws, _, err := websocket.Dial(dialCtx, "ws"+strings.TrimPrefix(ts.URL, "http"), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
		if err != nil {
			t.Fatalf("dialling: %v", err)
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		// The first frame is "ready", sent once the hub knows the socket.
		if _, _, err := ws.Read(dialCtx); err != nil {
			t.Fatalf("reading ready: %v", err)
		}
		return ws
	}
	closeCode := func(ws *websocket.Conn) websocket.StatusCode {
		readCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for {
			if _, _, err := ws.Read(readCtx); err != nil {
				return websocket.CloseStatus(err)
			}
		}
	}

	aliceSocket, bobSocket := dial("ngp_alice"), dial("ngp_bob")
	awaitSubscription(t, listening(t, url, DropSockets(hub)))
	pub := newPublisher(t, url)

	pub.publish(t, "token.revoked", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED, alice.ID)
	if got := closeCode(aliceSocket); got != realtime.CloseTokenSuspended {
		t.Errorf("a revoked token's socket closed with %d, want %d", got, realtime.CloseTokenSuspended)
	}

	pub.publish(t, "token.deleted", eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED, bob.ID)
	if got := closeCode(bobSocket); got != realtime.CloseInvalidToken {
		t.Errorf("a deleted token's socket closed with %d, want %d", got, realtime.CloseInvalidToken)
	}
}

// fakeReverifier records how often CatchUp asked the hub to re-verify.
type fakeReverifier struct {
	mu    sync.Mutex
	calls int
}

func (r *fakeReverifier) ReverifyAll() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.calls
}

func (r *fakeReverifier) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestCatchUpAsksTheHubToReverify(t *testing.T) {
	hub := &fakeReverifier{}
	catchUp := CatchUp(hub)
	catchUp()
	catchUp()
	if got := hub.count(); got != 2 {
		t.Errorf("ReverifyAll was called %d time(s), want 2", got)
	}
}

// Events published while the listener was away are not redelivered, so every
// subscription - the first and each one after a reconnection - is a moment
// to catch up on them.
func TestOnSubscribedRunsOnEverySubscription(t *testing.T) {
	url := brokerURL(t)

	l, err := NewListener(url, func(*eventsv1.TokenEvent) {})
	if err != nil {
		t.Fatalf("NewListener: %v", err)
	}
	l.backoff = 10 * time.Millisecond
	hub := &fakeReverifier{}
	l.OnSubscribed = CatchUp(hub)
	subscribed := make(chan *amqp.Connection, 8)
	l.subscribed = func(conn *amqp.Connection) { subscribed <- conn }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// OnSubscribed runs before the test hook, so each subscription seen here
	// has already been caught up on.
	first := awaitSubscription(t, subscribed)
	if got := hub.count(); got != 1 {
		t.Fatalf("after subscribing, ReverifyAll was called %d time(s), want 1", got)
	}
	_ = first.Close()
	awaitSubscription(t, subscribed)
	if got := hub.count(); got != 2 {
		t.Errorf("after resubscribing, ReverifyAll was called %d time(s), want 2", got)
	}
}

// End to end on this side of the broker: a token suspended while the
// listener was away loses its socket once the listener is back, though the
// event announcing it was never heard and the periodic re-verify is nowhere
// near due.
func TestResubscribingCatchesUpOnAMissedEvent(t *testing.T) {
	url := brokerURL(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := realtime.NewHub(rdb, "test:events")
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("starting hub: %v", err)
	}

	auth := authntest.New()
	auth.Issue("ngp_alice")
	ts := httptest.NewServer(&realtime.Server{
		Hub: hub, Verifier: auth, ReverifyEvery: time.Hour, CatchUpSpread: 20 * time.Millisecond,
	})
	t.Cleanup(ts.Close)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	ws, _, err := websocket.Dial(dialCtx, "ws"+strings.TrimPrefix(ts.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer ngp_alice"}},
	})
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	if _, _, err := ws.Read(dialCtx); err != nil {
		t.Fatalf("reading ready: %v", err)
	}

	// Suspended before the listener exists: the event, had auth sent one,
	// went to nobody.
	auth.Suspend("ngp_alice")

	l, err := NewListener(url, DropSockets(hub))
	if err != nil {
		t.Fatalf("NewListener: %v", err)
	}
	l.OnSubscribed = CatchUp(hub)
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(runCtx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})

	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()
	for {
		if _, _, err := ws.Read(readCtx); err != nil {
			if got := websocket.CloseStatus(err); got != realtime.CloseTokenSuspended {
				t.Errorf("the socket closed with %d, want %d", got, realtime.CloseTokenSuspended)
			}
			return
		}
	}
}
