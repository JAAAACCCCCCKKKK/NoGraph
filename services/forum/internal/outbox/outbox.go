// Package outbox announces what the forum has done to the rest of the
// platform, through RabbitMQ, without letting the broker's availability decide
// whether an announcement is made.
//
// It is a transactional outbox, the same design as the auth service's
// internal/events (the modules do not import one another, so it is a copy). A
// handler calls Record inside the transaction that makes a change, which
// writes the event to the outbox_events table: the event is committed if and
// only if the change is. Run then publishes what it finds there and deletes
// each row once the broker has confirmed it.
//
// The guarantee is at least once. A relay that dies between a confirmed
// publish and the delete publishes that event again on its next pass, so
// subscribers must tolerate a repeat. Several replicas may run the relay at
// once; they take rows with SKIP LOCKED and never send the same one
// concurrently, though they may interleave, so order is not promised either.
//
// Events are optional. Without AMQP_URL there is no Outbox, and a nil *Outbox
// is valid: Record writes nothing and Wake does nothing.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Exchange is the topic exchange every forum event is published to. It is
// part of the contract in proto/nograph/events/v1: subscribers bind their
// queues to it by name.
const Exchange = "nograph.forum"

const (
	// batchSize is how many events one pass takes. A pass holds its rows
	// locked while it publishes them, so this also bounds how long that is.
	batchSize = 100

	// defaultPollEvery is how often the relay looks for work nobody woke it
	// for: events another replica recorded and then died holding, and events
	// that failed to publish last time. Wake covers the ordinary case.
	defaultPollEvery = 2 * time.Second

	// publishTimeout bounds one publish, confirm included.
	publishTimeout = 5 * time.Second

	// shutdownGrace is how long a pass goes on once it is told to stop - to
	// finish the publish in hand and commit what it sent - and how long the
	// last pass Run makes after that has to send. Run returns within three
	// of these of being told to stop.
	shutdownGrace = 3 * time.Second
)

// Publisher sends one message to Exchange and returns once the broker has
// taken responsibility for it. An error means it may or may not have been
// delivered, and the relay will send it again. id is the event's ID, carried
// as the message ID.
type Publisher interface {
	Publish(ctx context.Context, id, routingKey string, body []byte) error
}

// outboxEvent is one row of outbox_events. The schema is owned by migration
// 000003; nothing outside this package reads or writes the table.
type outboxEvent struct {
	ID         uuid.UUID `gorm:"type:uuid;primaryKey"`
	RoutingKey string    `gorm:"not null"`
	Payload    []byte    `gorm:"not null"`
	CreatedAt  time.Time `gorm:"not null;default:now()"`
}

func (outboxEvent) TableName() string { return "outbox_events" }

// Notification is what a recipient is shown. Chat bounds each field; see
// NotificationEvent in the contract.
type Notification struct {
	Kind  string
	Title string
	Body  string
	Link  string
}

// Outbox records events and relays them to a Publisher.
type Outbox struct {
	db        *gorm.DB
	publisher Publisher
	wake      chan struct{}
	pollEvery time.Duration
}

// New builds an outbox over db that relays through publisher. Nothing is
// relayed until Run is called.
func New(db *gorm.DB, publisher Publisher) *Outbox {
	return &Outbox{
		db:        db,
		publisher: publisher,
		// Buffered by one: a wake-up that arrives while the relay is busy is
		// remembered, and any number of them collapse into a single pass.
		wake:      make(chan struct{}, 1),
		pollEvery: defaultPollEvery,
	}
}

// RecordNotification writes a notification event for recipients to the
// outbox using tx, which must be the transaction making the change the
// notification is about: that is the whole guarantee. An error must fail that
// transaction.
//
// On a nil Outbox, or with no recipients, it writes nothing and returns nil.
func (o *Outbox) RecordNotification(tx *gorm.DB, recipients []uuid.UUID, n Notification) error {
	if o == nil || len(recipients) == 0 {
		return nil
	}
	if n.Kind == "" {
		return errors.New("a notification needs a kind")
	}

	ids := make([]string, 0, len(recipients))
	for _, r := range recipients {
		ids = append(ids, r.String())
	}
	id := uuid.New()
	return o.record(tx, id, "notification."+n.Kind, &eventsv1.NotificationEvent{
		EventId:      id.String(),
		RecipientIds: ids,
		Notification: &eventsv1.Notification{Kind: n.Kind, Title: n.Title, Body: n.Body, Link: n.Link},
		OccurredAt:   timestamppb.Now(),
	})
}

// ThreadDeletedKey is the routing key of a ThreadDeletedEvent; see the
// contract in proto/nograph/events/v1/thread.proto.
const ThreadDeletedKey = "thread.deleted"

// RecordThreadDeleted writes the announcement that a thread was deleted to
// the outbox using tx, which must be the transaction deleting it. An error
// must fail that transaction. A no-op on a nil Outbox.
func (o *Outbox) RecordThreadDeleted(tx *gorm.DB, threadID uuid.UUID, title, boardSlug string) error {
	if o == nil {
		return nil
	}
	id := uuid.New()
	return o.record(tx, id, ThreadDeletedKey, &eventsv1.ThreadDeletedEvent{
		EventId:    id.String(),
		ThreadId:   threadID.String(),
		Title:      title,
		BoardSlug:  boardSlug,
		OccurredAt: timestamppb.Now(),
	})
}

func (o *Outbox) record(tx *gorm.DB, id uuid.UUID, routingKey string, event proto.Message) error {
	payload, err := proto.Marshal(event)
	if err != nil {
		return fmt.Errorf("encoding %s event: %w", routingKey, err)
	}
	if err := tx.Create(&outboxEvent{ID: id, RoutingKey: routingKey, Payload: payload}).Error; err != nil {
		return fmt.Errorf("recording %s event: %w", routingKey, err)
	}
	return nil
}

// Wake asks the relay to look at the outbox now rather than on its next poll.
// Call it after the transaction that recorded an event has committed, so the
// event leaves in milliseconds. It never blocks, and forgetting it costs only
// the poll interval. A no-op on a nil Outbox.
func (o *Outbox) Wake() {
	if o == nil {
		return
	}
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// Run relays recorded events until ctx is cancelled, then makes one last
// bounded pass, so that an event recorded just before shutdown is sent rather
// than left for whoever starts next. Events still in the outbox when it
// returns stay there, for the next start or another replica.
//
// A pass in progress when ctx is cancelled is finished rather than torn;
// see relayBatch.
func (o *Outbox) Run(ctx context.Context) {
	ticker := time.NewTicker(o.pollEvery)
	defer ticker.Stop()

	// An unreachable broker fails every pass, so only the change of state is
	// logged: once when the relay stalls, once when it recovers.
	stalled := false
	for ctx.Err() == nil {
		err := o.drain(ctx)
		switch {
		case ctx.Err() != nil:
			// Cancelled mid-pass: whatever failed, failed because of that.
		case err != nil && !stalled:
			stalled = true
			log.Printf("outbox: relay stalled, events are queueing in the outbox: %v", err)
		case err == nil && stalled:
			stalled = false
			log.Println("outbox: relay recovered")
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-o.wake:
		}
	}

	last, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := o.drain(last); err != nil {
		log.Printf("outbox: stopping with events still in the outbox: %v", err)
	}
}

// drain relays until the outbox is empty, a pass fails or ctx is done.
func (o *Outbox) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		n, err := o.relayBatch(ctx)
		if err != nil {
			return err
		}
		if n < batchSize {
			return nil
		}
	}
	return ctx.Err()
}

// relayBatch publishes up to batchSize of the oldest events and deletes the
// ones the broker confirmed, reporting how many that was.
//
// The rows are locked for the length of the pass, which is what keeps two
// replicas from sending the same event at the same moment; SKIP LOCKED sends
// the second one on to the rows after them instead of making it wait.
//
// A publish that fails ends the pass, but the deletions before it are still
// committed: those events were delivered, and rolling them back would send
// every one of them again.
//
// For the same reason ctx ends the pass but not its transaction. Once ctx is
// done the pass sends nothing more; it finishes the publish in hand and
// commits what it sent, with shutdownGrace to do it in. Cut off halfway, the
// transaction would roll back, so the events already sent would go out again;
// and its row locks would outlast it for a moment, long enough for Run's last
// pass to skip those rows and leave them behind.
func (o *Outbox) relayBatch(ctx context.Context) (int, error) {
	var (
		sent       []uuid.UUID
		publishErr error
	)
	txCtx, release := outlive(ctx, shutdownGrace)
	defer release()
	err := o.db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		var batch []outboxEvent
		if err := tx.
			Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Order("created_at, id").
			Limit(batchSize).
			Find(&batch).Error; err != nil {
			return fmt.Errorf("reading the outbox: %w", err)
		}

		for _, event := range batch {
			if err := ctx.Err(); err != nil {
				publishErr = fmt.Errorf("stopped before sending them all: %w", err)
				break
			}
			publishCtx, cancel := context.WithTimeout(txCtx, publishTimeout)
			publishErr = o.publisher.Publish(publishCtx, event.ID.String(), event.RoutingKey, event.Payload)
			cancel()
			if publishErr != nil {
				metrics.OutboxPublishFailures.Inc()
				break
			}
			metrics.OutboxPublished.Inc()
			sent = append(sent, event.ID)
		}

		if len(sent) == 0 {
			return nil
		}
		if err := tx.Where("id IN ?", sent).Delete(&outboxEvent{}).Error; err != nil {
			return fmt.Errorf("clearing relayed events: %w", err)
		}
		return nil
	})
	if err != nil {
		// Nothing was deleted, so everything published in this pass will be
		// published again: at least once, as promised.
		return 0, errors.Join(err, publishErr)
	}
	if publishErr != nil {
		return len(sent), fmt.Errorf("publishing: %w", publishErr)
	}
	return len(sent), nil
}

// outlive returns a context that ctx's cancellation reaches only grace later,
// for work that must not be cut off halfway: it gets that long to finish what
// it started. Call release when the work is done.
func outlive(ctx context.Context, grace time.Duration) (_ context.Context, release context.CancelFunc) {
	detached, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-detached.Done():
		}
	})
	return detached, func() {
		stop()
		cancel()
	}
}
