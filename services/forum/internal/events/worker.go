package events

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/protobuf/proto"
)

const (
	// deletedKey is the routing key of the token event DeletedTokens takes.
	deletedKey = "token.deleted"

	// NotificationsExchange is the topic exchange the forum publishes
	// notifications to, and notificationKey binds every notification on it,
	// whatever its kind. Both are part of the contract in
	// proto/nograph/events/v1/notification.proto.
	NotificationsExchange = "nograph.forum"
	notificationKey       = "notification.#"

	// threadDeletedKey is the routing key the forum announces a deleted
	// thread with, on the same exchange; see
	// proto/nograph/events/v1/thread.proto.
	threadDeletedKey = "thread.deleted"

	// prefetch is how many unacknowledged messages the broker lets one
	// replica hold. Small, so that a replica that is struggling does not sit
	// on work another could be doing.
	prefetch = 8

	// deliveryLimit is how many times a message is handed out before one that
	// is still failing is moved to the dead-letter queue. With retries spaced
	// from minRetryDelay doubling up to maxRetryDelay, that rides out roughly
	// a quarter of an hour of the database being away.
	deliveryLimit = 20

	minRetryDelay = time.Second
	maxRetryDelay = time.Minute

	// handleTimeout bounds the work done for one message.
	handleTimeout = 30 * time.Second
)

// ErrUnprocessable marks a failure that trying again cannot cure, such as a
// body that is not the event it should be. A WorkHandler wraps it, and the
// message goes straight to the dead-letter queue instead of being retried.
var ErrUnprocessable = errors.New("unprocessable message")

// WorkHandler does the work one message calls for, given its body. It may be
// called more than once for the same message - delivery is at least once - so
// the work must be safe to repeat. An error has the message retried later,
// unless it wraps ErrUnprocessable.
type WorkHandler func(ctx context.Context, body []byte) error

// Subscription is what a Worker consumes: a durable queue of its own, bound
// to an exchange by a routing-key pattern.
type Subscription struct {
	// Queue is the durable queue every replica of the service shares. Its
	// dead-letter queue is DeadLetterQueue(Queue).
	Queue string
	// Exchange is the topic exchange the messages are published to, and Key
	// the binding pattern on it.
	Exchange string
	Key      string
}

// DeletedTokens is the subscription for auth's token.deleted events, on queue.
func DeletedTokens(queue string) Subscription {
	return Subscription{Queue: queue, Exchange: Exchange, Key: deletedKey}
}

// Notifications is the subscription for every notification the forum sends,
// on queue.
func Notifications(queue string) Subscription {
	return Subscription{Queue: queue, Exchange: NotificationsExchange, Key: notificationKey}
}

// DeletedThreads is the subscription for the forum's thread.deleted events,
// on queue.
func DeletedThreads(queue string) Subscription {
	return Subscription{Queue: queue, Exchange: NotificationsExchange, Key: threadDeletedKey}
}

// ForgetDeletedTokens returns the WorkHandler that removes what this service
// keeps about a token once auth announces that the token was deleted. forget
// must be safe to repeat.
//
// Only deletion is acted on. A suspension can be lifted, and a revoked token
// stays on record in auth as the tombstone of a ban, so neither is a reason
// to remove anything.
func ForgetDeletedTokens(forget func(ctx context.Context, actor uuid.UUID) error) WorkHandler {
	return func(ctx context.Context, body []byte) error {
		var event eventsv1.TokenEvent
		if err := proto.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("%w: not a token event: %v", ErrUnprocessable, err)
		}
		if event.GetType() != eventsv1.TokenEventType_TOKEN_EVENT_TYPE_DELETED {
			// The queue is bound to token.deleted alone; anything else is not
			// ours to act on.
			return nil
		}
		id, err := uuid.Parse(event.GetTokenId())
		if err != nil {
			return fmt.Errorf("%w: token event %s has a malformed token id: %v", ErrUnprocessable, event.GetEventId(), err)
		}
		if err := forget(ctx, id); err != nil {
			return fmt.Errorf("token event %s: %w", event.GetEventId(), err)
		}
		return nil
	}
}

// StoreNotifications returns the WorkHandler that hands each notification
// event to store. store must be safe to repeat for the same event. An error
// from it that wraps invalid means the event can never be stored - its text
// is out of bounds, say - and it is dead-lettered rather than retried.
func StoreNotifications(store func(ctx context.Context, event *eventsv1.NotificationEvent) error, invalid error) WorkHandler {
	return func(ctx context.Context, body []byte) error {
		var event eventsv1.NotificationEvent
		if err := proto.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("%w: not a notification event: %v", ErrUnprocessable, err)
		}
		if err := store(ctx, &event); err != nil {
			if invalid != nil && errors.Is(err, invalid) {
				return fmt.Errorf("%w: notification event %s: %v", ErrUnprocessable, event.GetEventId(), err)
			}
			return fmt.Errorf("notification event %s: %w", event.GetEventId(), err)
		}
		return nil
	}
}

// DeletedThread is a thread.deleted event, checked.
type DeletedThread struct {
	EventID    uuid.UUID
	ThreadID   uuid.UUID
	Title      string
	OccurredAt time.Time
}

// DetachDeletedThreads returns the WorkHandler that hands each thread.deleted
// event to detach, which must be safe to repeat. An event whose IDs are not
// UUIDs can never be acted on, and is dead-lettered rather than retried.
func DetachDeletedThreads(detach func(ctx context.Context, thread DeletedThread) error) WorkHandler {
	return func(ctx context.Context, body []byte) error {
		var event eventsv1.ThreadDeletedEvent
		if err := proto.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("%w: not a thread event: %v", ErrUnprocessable, err)
		}
		eventID, err := uuid.Parse(event.GetEventId())
		if err != nil {
			return fmt.Errorf("%w: thread event id %q is not a UUID", ErrUnprocessable, event.GetEventId())
		}
		threadID, err := uuid.Parse(event.GetThreadId())
		if err != nil {
			return fmt.Errorf("%w: thread event %s has a malformed thread id: %v", ErrUnprocessable, eventID, err)
		}
		thread := DeletedThread{EventID: eventID, ThreadID: threadID, Title: event.GetTitle(), OccurredAt: time.Now()}
		if at := event.GetOccurredAt(); at != nil {
			thread.OccurredAt = at.AsTime()
		}
		if err := detach(ctx, thread); err != nil {
			return fmt.Errorf("thread event %s: %w", eventID, err)
		}
		return nil
	}
}

// DeadLetterQueue names the queue that holds the messages a Worker on queue
// gave up on, for someone to look at and, once the cause is fixed, move back.
func DeadLetterQueue(queue string) string { return queue + ".dead" }

// Worker consumes messages that call for work done once per service rather
// than once per replica: forgetting a deleted token, storing a notification.
//
// Its queue is durable and shared. Every replica of the service consumes from
// it and the broker hands each message to one of them, so the work is done
// once however many replicas there are; and a message waits in the queue
// while none is running, so it is not lost to a deploy.
//
// A message is acknowledged only once its work has been done. One whose work
// fails is held for a pause that grows with each failure and then handed back
// to the queue, so a database outage is waited out rather than spun on. Once
// a message has been handed out deliveryLimit times and fails again, it is
// moved to DeadLetterQueue(queue) instead of being retried for ever.
//
// The worker counts those deliveries itself, from the count a quorum queue
// stamps on each one. The queue's own x-delivery-limit cannot do it: on
// RabbitMQ 4 a requeue by basic.nack does not count toward that limit, so a
// message that always fails would cycle indefinitely. The argument stays on
// the queue as the broker's backstop for what it does count.
type Worker struct {
	url    string
	sub    Subscription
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

// NewWorker validates url and returns a worker that consumes sub. Like
// NewListener, it does not connect.
func NewWorker(url string, sub Subscription, handle WorkHandler) (*Worker, error) {
	if _, err := amqp.ParseURI(url); err != nil {
		return nil, fmt.Errorf("parsing AMQP_URL: %w", err)
	}
	if sub.Queue == "" || sub.Exchange == "" || sub.Key == "" {
		return nil, errors.New("a worker needs a queue, an exchange and a binding key")
	}
	return &Worker{
		url: url, sub: sub, handle: handle,
		backoff: minBackoff, retryDelay: minRetryDelay, retryCeiling: maxRetryDelay,
	}, nil
}

// Run consumes until ctx is cancelled, reconnecting whenever the broker goes
// away. Messages published meanwhile wait in the queue.
func (w *Worker) Run(ctx context.Context) {
	keepConsuming(ctx, w.sub.Queue, w.sub.Queue, w.backoff, w.consume)
}

// consume holds one subscription for as long as it lasts. It reports whether
// the subscription was ever established, and why it ended.
func (w *Worker) consume(ctx context.Context) (established bool, err error) {
	conn, ch, err := open(w.url, w.sub.Exchange)
	if err != nil {
		return false, err
	}
	// Closing returns every message still unacknowledged to the queue, for
	// this replica or another to take.
	defer func() { _ = conn.Close() }()

	// Declared by every replica, identically: the first creates them, and
	// the rest find them as they are. Changing an argument here needs the
	// queue deleted first, or the broker refuses the declaration.
	queue, dead := w.sub.Queue, DeadLetterQueue(w.sub.Queue)
	if _, err := ch.QueueDeclare(dead, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
	}); err != nil {
		return false, fmt.Errorf("declaring %s: %w", dead, err)
	}
	if _, err := ch.QueueDeclare(queue, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg:  amqp.QueueTypeQuorum,
		"x-delivery-limit": deliveryLimit,
		// Through the default exchange, which routes by queue name.
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": dead,
	}); err != nil {
		return false, fmt.Errorf("declaring %s: %w", queue, err)
	}
	if err := ch.QueueBind(queue, w.sub.Key, w.sub.Exchange, false, nil); err != nil {
		return false, fmt.Errorf("binding %s to %s: %w", queue, w.sub.Exchange, err)
	}
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return false, fmt.Errorf("setting the prefetch: %w", err)
	}

	// Not exclusive, and acknowledged by hand: every replica consumes, and
	// a message leaves the queue only once its work is done.
	deliveries, err := ch.Consume(queue, "", false, false, false, false, nil)
	if err != nil {
		return false, fmt.Errorf("consuming %s: %w", queue, err)
	}

	log.Printf("events: consuming %s", queue)
	metrics.AMQPConsumerUp.WithLabelValues(queue).Set(1)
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
	handleCtx, cancel := context.WithTimeout(ctx, handleTimeout)
	err := w.handle(handleCtx, delivery.Body)
	cancel()

	// A failed acknowledgement needs no handling: the message stays in the
	// queue and comes back, and the work is safe to repeat.
	switch {
	case err == nil:
		_ = delivery.Ack(false)
		w.count("acked")

	case ctx.Err() != nil:
		// Shutting down. Left unacknowledged, the message goes back to the
		// queue when the connection closes.

	case errors.Is(err, ErrUnprocessable):
		log.Printf("events: dead-lettering a message from %s: %v", w.sub.Queue, err)
		_ = delivery.Nack(false, false)
		w.count("dead_lettered")

	default:
		earlier := priorDeliveries(delivery)
		if earlier+1 >= deliveryLimit {
			log.Printf("events: dead-lettering a message from %s after %d deliveries: %v", w.sub.Queue, earlier+1, err)
			_ = delivery.Nack(false, false)
			w.count("dead_lettered")
			return
		}
		wait := w.retryAfter(earlier)
		log.Printf("events: a message from %s failed, handing it back in %s: %v", w.sub.Queue, wait, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		_ = delivery.Nack(false, true)
		w.count("retried")
	}
}

// count records what became of one message from this worker's queue.
func (w *Worker) count(outcome string) {
	metrics.AMQPMessages.WithLabelValues(w.sub.Queue, outcome).Inc()
}

// retryAfter is the pause before handing back a message that has already
// been delivered this many times before: retryDelay, doubling with each, up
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

// priorDeliveries reads how many times the broker handed this message out
// before this delivery, which a quorum queue stamps on it. A first delivery
// carries no count.
//
// RabbitMQ 4 records every earlier delivery in x-acquired-count, and keeps
// x-delivery-count for the ones it considers failed, which a requeue is not;
// RabbitMQ 3 counted requeues in x-delivery-count. Taking the larger reads
// either correctly. A message handed back unprocessed - its replica shut down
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
