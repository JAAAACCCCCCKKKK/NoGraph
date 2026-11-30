package events

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/protobuf/proto"
)

const (
	// deletedKey is the routing key of the one kind of token event a Worker
	// takes.
	deletedKey = "token.deleted"

	// prefetch is how many unacknowledged events the broker lets one replica
	// hold. Small, so that a replica that is struggling does not sit on work
	// another could be doing.
	prefetch = 8

	// deliveryLimit is how many times an event is handed out before one that
	// is still failing is moved to the dead-letter queue. With retries spaced
	// from minRetryDelay doubling up to maxRetryDelay, that rides out roughly
	// a quarter of an hour of the database being away.
	deliveryLimit = 20

	minRetryDelay = time.Second
	maxRetryDelay = time.Minute

	// handleTimeout bounds the work done for one event.
	handleTimeout = 30 * time.Second
)

// ErrUnprocessable marks a failure that trying again cannot cure, such as an
// event naming a token ID that is not one. A WorkHandler wraps it, and the
// event goes straight to the dead-letter queue instead of being retried.
var ErrUnprocessable = errors.New("unprocessable token event")

// WorkHandler does the work one token event calls for. It may be called more
// than once for the same event - delivery is at least once - so the work must
// be safe to repeat. An error has the event retried later, unless it wraps
// ErrUnprocessable.
type WorkHandler func(ctx context.Context, event *eventsv1.TokenEvent) error

// ForgetDeletedTokens returns the WorkHandler that removes what this service
// keeps about a token once auth announces that the token was deleted. forget
// must be safe to repeat.
//
// Only deletion is acted on. A suspension can be lifted, and a revoked token
// stays on record in auth as the tombstone of a ban, so neither is a reason
// to remove anything.
func ForgetDeletedTokens(forget func(ctx context.Context, actor uuid.UUID) error) WorkHandler {
	return func(ctx context.Context, event *eventsv1.TokenEvent) error {
		if event.GetType() != eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED {
			// The queue is bound to token.deleted alone; anything else is not
			// ours to act on.
			return nil
		}
		id, err := uuid.Parse(event.GetTokenId())
		if err != nil {
			return fmt.Errorf("%w: malformed token id: %v", ErrUnprocessable, err)
		}
		return forget(ctx, id)
	}
}

// DeadLetterQueue names the queue that holds the events a Worker on queue
// gave up on, for someone to look at and, once the cause is fixed, move back.
func DeadLetterQueue(queue string) string { return queue + ".dead" }

// Worker consumes the token events that call for work done once per service
// rather than once per replica: today, forgetting a deleted token.
//
// Its queue is durable and shared. Every replica of the service consumes from
// it and the broker hands each event to one of them, so the work is done once
// however many replicas there are; and an event waits in the queue while none
// is running, so it is not lost to a deploy.
//
// An event is acknowledged only once its work has been done. One whose work
// fails is held for a pause that grows with each failure and then handed back
// to the queue, so a database outage is waited out rather than spun on. Once
// an event has been handed out deliveryLimit times and fails again, it is
// moved to DeadLetterQueue(queue) instead of being retried for ever.
//
// The worker counts those deliveries itself, from the count a quorum queue
// stamps on each one. The queue's own x-delivery-limit cannot do it: on
// RabbitMQ 4 a requeue by basic.nack does not count toward that limit, so an
// event that always fails would cycle indefinitely. The argument stays on the
// queue as the broker's backstop for what it does count.
type Worker struct {
	url    string
	queue  string
	handle WorkHandler

	// subscribed, when set, is called each time consuming starts, with the
	// connection it is held on. Tests use it to know when publishing will be
	// heard, and to take the connection away.
	subscribed func(conn *amqp.Connection)
	// backoff overrides minBackoff, and retryDelay and retryCeiling
	// minRetryDelay and maxRetryDelay, so tests need not wait seconds.
	backoff      time.Duration
	retryDelay   time.Duration
	retryCeiling time.Duration
}

// NewWorker validates url and returns a worker that consumes queue. Like
// NewListener, it does not connect.
func NewWorker(url, queue string, handle WorkHandler) (*Worker, error) {
	if _, err := amqp.ParseURI(url); err != nil {
		return nil, fmt.Errorf("parsing AMQP_URL: %w", err)
	}
	if queue == "" {
		return nil, errors.New("a worker needs a queue name")
	}
	return &Worker{
		url: url, queue: queue, handle: handle,
		backoff: minBackoff, retryDelay: minRetryDelay, retryCeiling: maxRetryDelay,
	}, nil
}

// Run consumes until ctx is cancelled, reconnecting whenever the broker goes
// away. Events published meanwhile wait in the queue.
func (w *Worker) Run(ctx context.Context) {
	keepConsuming(ctx, w.queue, w.backoff, w.consume)
}

// consume holds one subscription for as long as it lasts. It reports whether
// the subscription was ever established, and why it ended.
func (w *Worker) consume(ctx context.Context) (established bool, err error) {
	conn, ch, err := open(w.url)
	if err != nil {
		return false, err
	}
	// Closing returns every event still unacknowledged to the queue, for
	// this replica or another to take.
	defer func() { _ = conn.Close() }()

	// Declared by every replica, identically: the first creates them, and
	// the rest find them as they are. Changing an argument here needs the
	// queue deleted first, or the broker refuses the declaration.
	dead := DeadLetterQueue(w.queue)
	if _, err := ch.QueueDeclare(dead, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
	}); err != nil {
		return false, fmt.Errorf("declaring %s: %w", dead, err)
	}
	if _, err := ch.QueueDeclare(w.queue, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg:  amqp.QueueTypeQuorum,
		"x-delivery-limit": deliveryLimit,
		// Through the default exchange, which routes by queue name.
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": dead,
	}); err != nil {
		return false, fmt.Errorf("declaring %s: %w", w.queue, err)
	}
	if err := ch.QueueBind(w.queue, deletedKey, Exchange, false, nil); err != nil {
		return false, fmt.Errorf("binding %s to %s: %w", w.queue, Exchange, err)
	}
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return false, fmt.Errorf("setting the prefetch: %w", err)
	}

	// Not exclusive, and acknowledged by hand: every replica consumes, and
	// an event leaves the queue only once its work is done.
	deliveries, err := ch.Consume(w.queue, "", false, false, false, false, nil)
	if err != nil {
		return false, fmt.Errorf("consuming %s: %w", w.queue, err)
	}

	log.Printf("events: taking deleted tokens from %s", w.queue)
	if w.subscribed != nil {
		w.subscribed(conn)
	}

	for {
		select {
		case <-ctx.Done():
			return true, nil
		case delivery, open := <-deliveries:
			if !open {
				return true, errors.New("the broker closed the subscription")
			}
			w.process(ctx, delivery)
		}
	}
}

// process does the work for one delivery and settles it.
func (w *Worker) process(ctx context.Context, delivery amqp.Delivery) {
	var event eventsv1.TokenEvent
	if err := proto.Unmarshal(delivery.Body, &event); err != nil {
		log.Printf("events: dead-lettering a malformed token event from %s: %v", w.queue, err)
		_ = delivery.Nack(false, false)
		return
	}

	handleCtx, cancel := context.WithTimeout(ctx, handleTimeout)
	err := w.handle(handleCtx, &event)
	cancel()

	// A failed acknowledgement needs no handling: the event stays in the
	// queue and comes back, and the work is safe to repeat.
	switch {
	case err == nil:
		_ = delivery.Ack(false)

	case ctx.Err() != nil:
		// Shutting down. Left unacknowledged, the event goes back to the
		// queue when the connection closes.

	case errors.Is(err, ErrUnprocessable):
		log.Printf("events: dead-lettering token event %s: %v", event.GetEventId(), err)
		_ = delivery.Nack(false, false)

	default:
		earlier := priorDeliveries(delivery)
		if earlier+1 >= deliveryLimit {
			log.Printf("events: dead-lettering token event %s after %d deliveries: %v", event.GetEventId(), earlier+1, err)
			_ = delivery.Nack(false, false)
			return
		}
		wait := w.retryAfter(earlier)
		log.Printf("events: token event %s failed, handing it back in %s: %v", event.GetEventId(), wait, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		_ = delivery.Nack(false, true)
	}
}

// retryAfter is the pause before handing back an event that has already
// failed this many times before: retryDelay, doubling with each failure, up
// to retryCeiling.
func (w *Worker) retryAfter(failures int) time.Duration {
	wait := w.retryDelay
	for range failures {
		if wait >= w.retryCeiling {
			break
		}
		wait *= 2
	}
	return min(wait, w.retryCeiling)
}

// priorDeliveries reads how many times the broker handed this event out before
// this delivery, which a quorum queue stamps on it. A first delivery carries
// no count.
//
// RabbitMQ 4 records every earlier delivery in x-acquired-count, and keeps
// x-delivery-count for the ones it considers failed, which a requeue is not;
// RabbitMQ 3 counted requeues in x-delivery-count. Taking the larger reads
// either correctly. An event handed back unprocessed - its replica shut down
// while holding it - counts too, which only brings dead-lettering a little
// sooner.
func priorDeliveries(delivery amqp.Delivery) int {
	return max(headerCount(delivery, "x-acquired-count"), headerCount(delivery, "x-delivery-count"))
}

func headerCount(delivery amqp.Delivery, name string) int {
	switch n := delivery.Headers[name].(type) {
	case int64:
		return int(n)
	case int32:
		return int(n)
	case int:
		return n
	}
	return 0
}
