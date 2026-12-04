// Package inbox keeps each actor's notifications: stored first, then pushed to
// whichever sockets the actor has open, so that a notification reaches a
// person who was offline when it was sent.
//
// Notifications arrive two ways and are stored the same way. With a broker,
// the forum records each one in its outbox and RabbitMQ brings it here
// (Receive, through the chat.notifications queue): it survives chat being
// down and the forum stopping. Without one, the forum calls the Notify RPC
// after the reply commits (Deliver): best effort, but stored all the same.
//
// An actor may have several clients at once - each terminal window, each
// browser tab - and they stay in step through the inbox's version: every
// change that a client must hear of moves the inbox to its next version and
// is pushed to all of them with the state it leaves the inbox in, and every
// listing carries the same state. See State, and migration 000004.
//
// An inbox is bounded. It keeps an actor's newest MaxPerActor notifications,
// trimming older ones as new ones arrive, and Sweep removes what has been
// read for longer than ReadRetention.
package inbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/events/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// MaxPerActor is how many notifications an inbox keeps. A new one past
	// it pushes the oldest out, read or not.
	MaxPerActor = 200
	// ReadRetention is how long a notification is kept once it has been read.
	ReadRetention = 30 * 24 * time.Hour
	// MaxRecipients caps how many actors one notification may name.
	MaxRecipients = 200

	// Limits on what a person is shown, in characters. They are part of the
	// contract (Notification in proto/nograph/events/v1/notification.proto)
	// and of the table (migration 000003).
	maxKind  = 64
	maxTitle = 200
	maxBody  = 500
	maxLink  = 500

	// sweepBatch bounds how many rows one sweep statement deletes, so a large
	// backlog is cleared in short transactions rather than one long one.
	sweepBatch = 1000
)

// ErrInvalid is returned for a notification that can never be stored as it
// is - text out of bounds, a recipient that is not an actor ID. Retrying it
// would fail the same way.
var ErrInvalid = errors.New("invalid notification")

// Notification is what a recipient is shown.
type Notification struct {
	Kind  string
	Title string
	Body  string
	Link  string
}

// Entry is one notification in an inbox, as a client sees it - over REST and
// in the "notification" socket frame alike.
type Entry struct {
	ID         int64      `json:"id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	Link       string     `json:"link"`
	OccurredAt time.Time  `json:"occurred_at"`
	ReadAt     *time.Time `json:"read_at"`
}

func toEntry(n models.Notification) Entry {
	return Entry{
		ID: n.ID, Kind: n.Kind, Title: n.Title, Body: n.Body, Link: n.Link,
		OccurredAt: n.OccurredAt, ReadAt: n.ReadAt,
	}
}

// Store reads and writes inboxes.
type Store struct {
	db  *gorm.DB
	hub *realtime.Hub
	// now is replaceable so a test can age what it has stored.
	now func() time.Time
}

// New builds a Store. hub may be nil, in which case nothing is pushed.
func New(db *gorm.DB, hub *realtime.Hub) *Store {
	return &Store{db: db, hub: hub, now: time.Now}
}

// Check reports whether n can be stored, wrapping ErrInvalid if not.
func Check(n Notification) error {
	switch {
	case n.Kind == "" || n.Title == "":
		return fmt.Errorf("%w: a notification needs a kind and a title", ErrInvalid)
	case utf8.RuneCountInString(n.Kind) > maxKind:
		return fmt.Errorf("%w: kind is longer than %d characters", ErrInvalid, maxKind)
	case utf8.RuneCountInString(n.Title) > maxTitle:
		return fmt.Errorf("%w: title is longer than %d characters", ErrInvalid, maxTitle)
	case utf8.RuneCountInString(n.Body) > maxBody:
		return fmt.Errorf("%w: body is longer than %d characters", ErrInvalid, maxBody)
	case utf8.RuneCountInString(n.Link) > maxLink:
		return fmt.Errorf("%w: link is longer than %d characters", ErrInvalid, maxLink)
	}
	return nil
}

// Receive stores a notification event from the broker. It wraps ErrInvalid
// for an event that can never be stored. Safe to repeat for the same event.
func (s *Store) Receive(ctx context.Context, event *eventsv1.NotificationEvent) error {
	eventID, err := uuid.Parse(event.GetEventId())
	if err != nil {
		return fmt.Errorf("%w: event id %q is not a UUID", ErrInvalid, event.GetEventId())
	}
	recipients := make([]uuid.UUID, 0, len(event.GetRecipientIds()))
	for _, raw := range event.GetRecipientIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fmt.Errorf("%w: recipient %q is not an actor id", ErrInvalid, raw)
		}
		recipients = append(recipients, id)
	}
	n := event.GetNotification()
	occurred := s.now()
	if at := event.GetOccurredAt(); at != nil {
		occurred = at.AsTime()
	}

	stored, err := s.Deliver(ctx, eventID, recipients,
		Notification{Kind: n.GetKind(), Title: n.GetTitle(), Body: n.GetBody(), Link: n.GetLink()}, occurred)
	if err != nil {
		return err
	}
	if stored > 0 {
		log.Printf("inbox: stored %s for %d recipient(s)", n.GetKind(), stored)
	}
	return nil
}

// Deliver stores n in each recipient's inbox and then pushes it to their open
// sockets, reporting how many inboxes it was newly stored in.
//
// eventID identifies the notification: delivering the same one to the same
// recipient again stores and pushes nothing, which is what makes a
// redelivered event harmless. A recipient whose token was deleted - a
// forgotten actor - is skipped; the database would refuse the row anyway.
//
// Each inbox it lands in moves to its next version, and the push - the entry
// with the inbox's new state - follows the commit. The push is best effort:
// the notification is in the inbox whether or not it reaches a socket, and a
// client that missed it sees the version skip.
func (s *Store) Deliver(ctx context.Context, eventID uuid.UUID, recipients []uuid.UUID, n Notification, occurredAt time.Time) (int, error) {
	if err := Check(n); err != nil {
		return 0, err
	}
	if len(recipients) > MaxRecipients {
		return 0, fmt.Errorf("%w: at most %d recipients", ErrInvalid, MaxRecipients)
	}
	if len(recipients) == 0 {
		return 0, nil
	}

	// Written in a fixed order: each row takes its recipient's lock (see
	// migration 000002_forgotten_actors), and two deliveries to the same
	// people must take those locks in the same order.
	ids := make([]string, 0, len(recipients))
	for _, r := range recipients {
		ids = append(ids, r.String())
	}
	array := "{" + strings.Join(ids, ",") + "}"

	type arrival struct {
		row   models.Notification
		state State
	}
	var arrived []arrival
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var stored []models.Notification
		if err := tx.Raw(`
			INSERT INTO notifications (actor_id, event_id, kind, title, body, link, occurred_at)
			SELECT r, ?, ?, ?, ?, ?, ?
			FROM (SELECT DISTINCT unnest(?::uuid[]) AS r) AS recipients
			WHERE NOT EXISTS (SELECT 1 FROM forgotten_actors f WHERE f.actor_id = r)
			ORDER BY r
			ON CONFLICT (actor_id, event_id) DO NOTHING
			RETURNING *`,
			eventID, n.Kind, n.Title, n.Body, n.Link, occurredAt, array,
		).Scan(&stored).Error; err != nil {
			return fmt.Errorf("storing notification: %w", err)
		}

		// The insert took each recipient's lock (the trigger from migration
		// 000002), so what follows - trimming, and numbering the change - is
		// ordered against every other change to these inboxes.
		for _, row := range stored {
			// Each inbox the notification landed in keeps its newest
			// MaxPerActor.
			if err := tx.Exec(`
				DELETE FROM notifications
				WHERE actor_id = ? AND id <= (
					SELECT id FROM notifications WHERE actor_id = ?
					ORDER BY id DESC OFFSET ? LIMIT 1)`,
				row.ActorID, row.ActorID, MaxPerActor,
			).Error; err != nil {
				return fmt.Errorf("trimming the inbox of %s: %w", row.ActorID, err)
			}
			state, err := bump(tx, row.ActorID)
			if err != nil {
				return err
			}
			arrived = append(arrived, arrival{row, state})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	for _, a := range arrived {
		s.push(ctx, a.row.ActorID, "notification", Arrival{Notification: toEntry(a.row), State: a.state})
	}
	return len(arrived), nil
}

// State is where an inbox stands. Every push and every listing carries it.
type State struct {
	// Unread counts the inbox's unread entries as of Version.
	Unread int64 `json:"unread_count"`
	// Version rises by exactly one with each change pushed to the actor's
	// sockets: a notification arriving, notifications being marked read. An
	// inbox that has never changed is at 0. See migration 000004.
	Version int64 `json:"version"`
}

// Arrival is the payload of the "notification" frame: the entry just stored,
// and the inbox's state with it in.
type Arrival struct {
	Notification Entry `json:"notification"`
	State
}

// Read is the payload of the "notifications.read" frame: the entries just
// marked read, when, and the inbox's state afterwards. Applying it twice, or
// after a later frame, changes nothing an entry's read_at does not already
// say.
type Read struct {
	IDs    []int64   `json:"ids"`
	ReadAt time.Time `json:"read_at"`
	State
}

// bump numbers a change to the actor's inbox - made in tx, which holds the
// actor's lock - and returns the state it leaves the inbox in.
//
// The count is read in the same statement, after the version row is locked:
// every other change to this inbox either committed before it or waits for
// this one, so the count is exactly the one the version names.
func bump(tx *gorm.DB, actor uuid.UUID) (State, error) {
	var state State
	err := tx.Raw(`
		WITH v AS (
			INSERT INTO inbox_versions (actor_id, version) VALUES (?, 1)
			ON CONFLICT (actor_id) DO UPDATE SET version = inbox_versions.version + 1
			RETURNING version)
		SELECT v.version,
			(SELECT count(*) FROM notifications WHERE actor_id = ? AND read_at IS NULL) AS unread
		FROM v`, actor, actor).Scan(&state).Error
	if err != nil {
		return State{}, fmt.Errorf("numbering a change to the inbox of %s: %w", actor, err)
	}
	return state, nil
}

// current reads the actor's inbox state without changing it.
func current(tx *gorm.DB, actor uuid.UUID) (State, error) {
	var state State
	err := tx.Raw(`
		SELECT COALESCE((SELECT version FROM inbox_versions WHERE actor_id = ?), 0) AS version,
			(SELECT count(*) FROM notifications WHERE actor_id = ? AND read_at IS NULL) AS unread`,
		actor, actor).Scan(&state).Error
	if err != nil {
		return State{}, fmt.Errorf("reading the state of the inbox of %s: %w", actor, err)
	}
	return state, nil
}

// lock takes the actor's lock for the rest of tx: the one the insert trigger
// takes (migration 000002), so a change made here and an arrival are ordered.
// Taken before anything else is touched, so two changes to one inbox never
// wait on each other's rows while holding the lock the other wants.
func lock(tx *gorm.DB, actor uuid.UUID) error {
	if err := tx.Exec("SELECT lock_actor(?)", actor).Error; err != nil {
		return fmt.Errorf("locking the inbox of %s: %w", actor, err)
	}
	return nil
}

// push sends a frame to every socket the actor has open - each of its
// clients, on whichever replicas hold them. A failure is logged: the change
// is already committed, and the version tells a client that missed it.
func (s *Store) push(ctx context.Context, actor uuid.UUID, frameType string, data any) {
	if s.hub == nil {
		return
	}
	// The topic every socket of the actor follows; see actorTopic in the
	// chat package.
	if err := s.hub.PublishTo(ctx, []string{"actor:" + actor.String()}, frameType, data); err != nil {
		log.Printf("inbox: pushing %s to %s: %v", frameType, actor, err)
	}
}

// Page is one page of an inbox.
type Page struct {
	Entries []Entry
	// NextBefore is the cursor for the next, older page, or nil if this is
	// the last.
	NextBefore *int64
	// State is the whole inbox's, not just this page's.
	State
}

// List returns an actor's inbox newest first: up to limit entries with an ID
// below before (0 for the newest), only the unread ones if unreadOnly.
//
// The entries and the state are read from one snapshot, so the page is
// exactly the inbox at that version: a client that applies the page and then
// any push above its version misses nothing.
func (s *Store) List(ctx context.Context, actor uuid.UUID, unreadOnly bool, before int64, limit int) (Page, error) {
	var page Page
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := current(tx, actor)
		if err != nil {
			return err
		}
		page.State = state

		q := tx.Where("actor_id = ?", actor)
		if unreadOnly {
			q = q.Where("read_at IS NULL")
		}
		if before > 0 {
			q = q.Where("id < ?", before)
		}
		var rows []models.Notification
		if err := q.Order("id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
			return fmt.Errorf("listing notifications: %w", err)
		}
		if len(rows) > limit {
			rows = rows[:limit]
			page.NextBefore = &rows[len(rows)-1].ID
		}
		page.Entries = make([]Entry, 0, len(rows))
		for _, row := range rows {
			page.Entries = append(page.Entries, toEntry(row))
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// MarkRead marks one of the actor's notifications read and returns the
// inbox's state afterwards, reporting false if the actor has no notification
// with that ID. If it was unread, every client of the actor is told; marking
// one already read changes nothing, keeps the time it was first read, and
// tells nobody.
func (s *Store) MarkRead(ctx context.Context, actor uuid.UUID, id int64) (State, bool, error) {
	return s.markRead(ctx, actor, func(tx *gorm.DB, now time.Time) ([]models.Notification, bool, error) {
		var changed []models.Notification
		if err := tx.Raw(`
			UPDATE notifications SET read_at = ?
			WHERE id = ? AND actor_id = ? AND read_at IS NULL
			RETURNING *`, now, id, actor).Scan(&changed).Error; err != nil {
			return nil, false, err
		}
		if len(changed) > 0 {
			return changed, true, nil
		}
		var n int64
		if err := tx.Model(&models.Notification{}).Where("id = ? AND actor_id = ?", id, actor).Count(&n).Error; err != nil {
			return nil, false, err
		}
		return nil, n > 0, nil
	})
}

// MarkAllRead marks every unread notification of the actor read and returns
// the inbox's state afterwards. If any were unread, every client of the
// actor is told which.
func (s *Store) MarkAllRead(ctx context.Context, actor uuid.UUID) (State, error) {
	state, _, err := s.markRead(ctx, actor, func(tx *gorm.DB, now time.Time) ([]models.Notification, bool, error) {
		var changed []models.Notification
		err := tx.Raw(`
			UPDATE notifications SET read_at = ?
			WHERE actor_id = ? AND read_at IS NULL
			RETURNING *`, now, actor).Scan(&changed).Error
		return changed, true, err
	})
	return state, err
}

// markRead runs mark - which returns the rows it marked read, and whether
// the notification it was asked about exists - under the actor's lock, numbers
// the change if there was one, and tells the actor's clients after the
// commit.
func (s *Store) markRead(ctx context.Context, actor uuid.UUID,
	mark func(tx *gorm.DB, now time.Time) ([]models.Notification, bool, error),
) (State, bool, error) {
	now := s.now()
	var (
		state   State
		found   bool
		changed []models.Notification
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lock(tx, actor); err != nil {
			return err
		}
		var err error
		if changed, found, err = mark(tx, now); err != nil {
			return fmt.Errorf("marking notifications read: %w", err)
		}
		if len(changed) == 0 {
			state, err = current(tx, actor)
			return err
		}
		state, err = bump(tx, actor)
		return err
	})
	if err != nil {
		return State{}, false, err
	}

	if len(changed) > 0 {
		ids := make([]int64, 0, len(changed))
		for _, row := range changed {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		s.push(ctx, actor, "notifications.read", Read{IDs: ids, ReadAt: changed[0].ReadAt.UTC(), State: state})
	}
	return state, found, nil
}

// Sweep deletes notifications read more than ReadRetention ago, in batches,
// and reports how many it deleted. Every replica may sweep; doing it twice
// costs nothing.
func (s *Store) Sweep(ctx context.Context) (int64, error) {
	cutoff := s.now().Add(-ReadRetention)
	var total int64
	for {
		res := s.db.WithContext(ctx).Exec(`
			DELETE FROM notifications WHERE id IN (
				SELECT id FROM notifications WHERE read_at < ? LIMIT ?)`,
			cutoff, sweepBatch)
		if res.Error != nil {
			return total, fmt.Errorf("sweeping read notifications: %w", res.Error)
		}
		total += res.RowsAffected
		if res.RowsAffected < sweepBatch {
			return total, nil
		}
	}
}

// RunSweeper sweeps now and then every interval until ctx is cancelled.
func (s *Store) RunSweeper(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if n, err := s.Sweep(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("inbox: %v", err)
			}
		} else if n > 0 {
			log.Printf("inbox: swept %d notification(s) read more than %s ago", n, ReadRetention)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
