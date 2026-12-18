// Package events listens to what other services announce through RabbitMQ -
// auth's token events, and in chat the forum's notifications - and acts on it
// here.
//
// It does two kinds of work, on two kinds of queue.
//
// Closing sockets (Listener). When a token is suspended, revoked or deleted,
// the sockets it opened are closed at once. Without this a socket learns of
// the change only on its next periodic re-verify (WS_REVERIFY_SECONDS), so a
// banned token goes on receiving events for up to that long. Every replica
// must hear every event, because any of them may hold the token's sockets.
// So each replica binds a queue of its own - exclusive, and deleted when the
// replica goes - rather than sharing one queue, which would hand each event
// to a single replica. Nothing is lost by the queue being temporary: a
// replica that is not running holds no sockets to close. A replica that is
// running but has lost the broker does miss events, so each time it
// subscribes again it has every socket re-verify (CatchUp).
//
// Work done once per service (Worker). When a token is deleted, what this
// service keeps about it is removed; and in chat, a notification the forum
// sends is stored in its recipients' inboxes. Neither may be done by every
// replica, nor lost to a deploy - so each is consumed from one durable queue
// that every replica shares; see worker.go.
//
// An event is a prompt, never the authority. Nothing here records token
// state, and no request is admitted or refused because of an event: auth's
// answer to VerifyToken still decides that, exactly as before.
package events

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/protobuf/proto"
)

const (
	// Exchange is the topic exchange auth publishes to, and bindingKey
	// selects every token event on it. Both are part of the contract in
	// proto/nograph/events/v1.
	Exchange   = "nograph.auth"
	bindingKey = "token.*"

	// listenerConsumer names the Listener in metrics. Its queue is named by
	// the broker afresh on every connection, so it cannot be named by that.
	listenerConsumer = "token-events"

	// dialTimeout bounds connecting to the broker.
	dialTimeout = 5 * time.Second
	// heartbeat is how often the connection proves it is alive, which is what
	// notices a broker that vanished without closing the socket.
	heartbeat = 10 * time.Second

	// A lost subscription is re-established after a pause that doubles from
	// minBackoff to maxBackoff while the broker stays away.
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// Handler acts on one token event. It may be called more than once for the
// same event, and for an event that is no longer current - a suspension that
// has since been lifted - so what it does must be safe to repeat and safe to
// do needlessly.
type Handler func(event *eventsv1.TokenEvent)

// Disconnector is the part of the socket hub DropSockets drives.
type Disconnector interface {
	Disconnect(actorID uuid.UUID, cause error) int
}

// DropSockets returns the Handler that closes a token's sockets on this
// replica when auth announces that the token was taken away.
//
// The close code is the one the socket's own re-verify would have chosen: a
// suspended or revoked token is "on hold", a deleted one no longer exists.
// Closing needlessly is harmless - the client reconnects, and that connection
// is verified against auth like any other.
func DropSockets(hub Disconnector) Handler {
	return func(event *eventsv1.TokenEvent) {
		var cause error
		switch event.GetType() {
		case eventsv1.TokenEventType_TOKEN_EVENT_TYPE_SUSPENDED,
			eventsv1.TokenEventType_TOKEN_EVENT_TYPE_REVOKED:
			cause = authn.ErrTokenSuspended
		case eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED:
			cause = authn.ErrInvalidToken
		default:
			// A kind added to the contract after this was built. Not ours to
			// act on, and not an error.
			return
		}

		id, err := uuid.Parse(event.GetTokenId())
		if err != nil {
			log.Printf("events: ignoring a token event with a malformed token id: %v", err)
			return
		}
		if n := hub.Disconnect(id, cause); n > 0 {
			log.Printf("events: closed %d socket(s) of token %s on %s", n, id, event.GetType())
		}
	}
}

// Reverifier is the part of the socket hub CatchUp drives.
type Reverifier interface {
	ReverifyAll() int
}

// CatchUp returns what a Listener should do each time it subscribes: have
// every socket on this replica re-verify its token within the next few
// seconds.
//
// Events published while the listener was not subscribed - the broker was
// down or unreachable, or had not been reached yet - were never delivered to
// it. Asking auth again is what finds the tokens they were about. It is not
// done on every event, only on subscribing, and it is an ordinary re-verify:
// a token that is still good keeps its socket.
func CatchUp(hub Reverifier) func() {
	return func() {
		if n := hub.ReverifyAll(); n > 0 {
			log.Printf("events: subscribed; re-verifying %d open socket(s) for any token event missed meanwhile", n)
		}
	}
}

// Listener subscribes to auth's token events and passes each to a Handler.
type Listener struct {
	url    string
	handle Handler

	// OnSubscribed, when set, is called each time a subscription is
	// established - the first time and after every reconnection - once the
	// queue is bound, so that anything published from then on will be heard.
	// Whatever was published before that was missed; this is the place to
	// make up for it (see CatchUp). Set it before Run.
	OnSubscribed func()

	// subscribed, when set, is called each time a subscription is
	// established, with the connection it is held on. Tests use it to know
	// when publishing will be heard, and to take the connection away.
	subscribed func(conn *amqp.Connection)
	// backoff overrides minBackoff, so tests need not wait a second.
	backoff time.Duration
}

// NewListener validates url and returns a listener for it. It does not
// connect: a malformed URL is a configuration error worth failing startup
// over, while an unreachable broker is something Run rides out.
func NewListener(url string, handle Handler) (*Listener, error) {
	if _, err := amqp.ParseURI(url); err != nil {
		return nil, fmt.Errorf("parsing AMQP_URL: %w", err)
	}
	return &Listener{url: url, handle: handle, backoff: minBackoff}, nil
}

// Run consumes events until ctx is cancelled, reconnecting whenever the
// broker goes away. Events published while it was disconnected are missed;
// OnSubscribed, and failing that the socket re-verify, covers them.
func (l *Listener) Run(ctx context.Context) {
	keepConsuming(ctx, "token events", listenerConsumer, l.backoff, l.consume)
}

// consume holds one subscription for as long as it lasts. It reports whether
// the subscription was ever established, and why it ended.
func (l *Listener) consume(ctx context.Context) (established bool, err error) {
	conn, ch, err := open(l.url, Exchange)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()

	// Named by the broker, exclusive to this connection and deleted with it:
	// one queue per replica, so every replica hears every event.
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		return false, fmt.Errorf("declaring a queue: %w", err)
	}
	if err := ch.QueueBind(queue.Name, bindingKey, Exchange, false, nil); err != nil {
		return false, fmt.Errorf("binding to %s: %w", Exchange, err)
	}

	// Acknowledged on delivery. There is nothing to retry: handling an event
	// is closing local sockets, which cannot fail, and a replica that dies
	// with events unread has no sockets left for them to matter to.
	deliveries, err := ch.Consume(queue.Name, "", true, true, false, false, nil)
	if err != nil {
		return false, fmt.Errorf("subscribing: %w", err)
	}

	log.Println("events: listening for token events")
	metrics.AMQPConsumerUp.WithLabelValues(listenerConsumer).Set(1)
	if l.OnSubscribed != nil {
		l.OnSubscribed()
	}
	if l.subscribed != nil {
		l.subscribed(conn)
	}

	for {
		select {
		case <-ctx.Done():
			return true, nil
		case delivery, open := <-deliveries:
			if !open {
				return true, errors.New("the broker closed the subscription")
			}
			l.deliver(delivery.Body)
		}
	}
}

// deliver decodes one message and hands it to the handler. A body that is not
// a TokenEvent is dropped: it cannot be made valid by trying again.
func (l *Listener) deliver(body []byte) {
	var event eventsv1.TokenEvent
	if err := proto.Unmarshal(body, &event); err != nil {
		log.Printf("events: dropping a malformed token event: %v", err)
		metrics.AMQPMessages.WithLabelValues(listenerConsumer, "dropped").Inc()
		return
	}
	l.handle(&event)
	metrics.AMQPMessages.WithLabelValues(listenerConsumer, "handled").Inc()
}

// keepConsuming runs consume until ctx is cancelled, starting it again after
// each time it ends. The pause in between doubles from backoff up to
// maxBackoff while consume keeps failing to establish itself, and starts over
// once it has.
//
// consumer is the name the subscription has in metrics. consume reports it up
// once subscribed; it is reported down from the start, and again each time
// consume ends, so a consumer that never manages to subscribe shows as down
// rather than not at all.
func keepConsuming(ctx context.Context, what, consumer string, backoff time.Duration, consume func(context.Context) (bool, error)) {
	up := metrics.AMQPConsumerUp.WithLabelValues(consumer)
	up.Set(0)
	wait := backoff
	for ctx.Err() == nil {
		established, err := consume(ctx)
		up.Set(0)
		if ctx.Err() != nil {
			return
		}
		if established {
			// It worked until now, so the next attempt starts from the
			// shortest wait again.
			wait = backoff
		}
		log.Printf("events: not consuming %s, retrying in %s: %v", what, wait, err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, maxBackoff)
	}
}

// open connects to the broker and opens a channel on which exchange exists.
// The caller closes the connection, which closes the channel with it.
func open(url, exchange string) (*amqp.Connection, *amqp.Channel, error) {
	conn, err := amqp.DialConfig(url, amqp.Config{
		Heartbeat: heartbeat,
		Locale:    "en_US",
		Dial:      amqp.DefaultDial(dialTimeout),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to the broker: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("opening a channel: %w", err)
	}

	// Declared here as well as by its publisher, identically, so that
	// whichever service starts first creates it and neither depends on the
	// other.
	if err := ch.ExchangeDeclare(exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("declaring the %s exchange: %w", exchange, err)
	}
	return conn, ch, nil
}
