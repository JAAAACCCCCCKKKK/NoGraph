package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// pushed is one frame the store published, as a client would receive it.
type pushed struct {
	Topics []string `json:"topics"`
	Frame  struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"frame"`
}

func (p pushed) state(t *testing.T) State {
	t.Helper()
	var s State
	if err := json.Unmarshal(p.Frame.Data, &s); err != nil {
		t.Fatalf("decoding %s: %v", p.Frame.Type, err)
	}
	return s
}

func (p pushed) read(t *testing.T) Read {
	t.Helper()
	var r Read
	if err := json.Unmarshal(p.Frame.Data, &r); err != nil {
		t.Fatalf("decoding %s: %v", p.Frame.Type, err)
	}
	return r
}

// syncedStore is a store whose pushes the test can see.
func syncedStore(t *testing.T) (*Store, <-chan pushed) {
	t.Helper()
	db := testdb.New(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ctx := context.Background()
	sub := rdb.Subscribe(ctx, "test:inbox")
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribing: %v", err)
	}

	out := make(chan pushed, 1024)
	go func() {
		for msg := range sub.Channel() {
			var p pushed
			if err := json.Unmarshal([]byte(msg.Payload), &p); err == nil {
				out <- p
			}
		}
	}()
	return New(db, realtime.NewHub(rdb, "test:inbox")), out
}

func next(t *testing.T, frames <-chan pushed) pushed {
	t.Helper()
	select {
	case p := <-frames:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was pushed")
		return pushed{}
	}
}

func quiet(t *testing.T, frames <-chan pushed) {
	t.Helper()
	select {
	case p := <-frames:
		t.Fatalf("pushed %s when nothing changed", p.Frame.Type)
	case <-time.After(200 * time.Millisecond):
	}
}

// The version is a count of the changes a client must hear of - arrivals and
// reads - so it moves by exactly one with each, and not at all for anything
// that changes nothing.
func TestTheVersionMovesWithEveryChangeAndNothingElse(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice := uuid.New()

	at := func(want State) {
		t.Helper()
		if got := list(t, s, alice).State; got != want {
			t.Fatalf("state = %+v, want %+v", got, want)
		}
	}

	at(State{Unread: 0, Version: 0})
	event := uuid.New()
	if _, err := s.Deliver(ctx, event, []uuid.UUID{alice}, reply, time.Now()); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	at(State{Unread: 1, Version: 1})
	deliver(t, s, reply, alice)
	at(State{Unread: 2, Version: 2})

	// A redelivery stores nothing.
	if _, err := s.Deliver(ctx, event, []uuid.UUID{alice}, reply, time.Now()); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	at(State{Unread: 2, Version: 2})

	newest := list(t, s, alice).Entries[0].ID
	if state, _, _ := s.MarkRead(ctx, alice, newest); state != (State{Unread: 1, Version: 3}) {
		t.Errorf("MarkRead returned %+v, want 1 unread at version 3", state)
	}
	// Marking it again, or one that is not there, changes nothing.
	_, _, _ = s.MarkRead(ctx, alice, newest)
	_, _, _ = s.MarkRead(ctx, alice, 1<<40)
	at(State{Unread: 1, Version: 3})

	if state, _ := s.MarkAllRead(ctx, alice); state != (State{Unread: 0, Version: 4}) {
		t.Errorf("MarkAllRead returned %+v, want none unread at version 4", state)
	}
	if state, _ := s.MarkAllRead(ctx, alice); state != (State{Unread: 0, Version: 4}) {
		t.Errorf("MarkAllRead with nothing unread returned %+v, want version 4 still", state)
	}
	if _, err := s.Sweep(ctx); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	at(State{Unread: 0, Version: 4})
}

// A read is pushed to every client of the actor - the frame goes to the
// actor's topic, which each of their sockets follows - naming exactly what
// became read, and nothing is pushed when nothing did.
func TestReadingIsPushedToTheActorsClients(t *testing.T) {
	s, frames := syncedStore(t)
	ctx := context.Background()
	alice := uuid.New()

	for range 3 {
		deliver(t, s, reply, alice)
		next(t, frames) // the arrival
	}
	entries := list(t, s, alice).Entries // newest first

	first := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return first }
	if _, _, err := s.MarkRead(ctx, alice, entries[1].ID); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	p := next(t, frames)
	r := p.read(t)
	if p.Frame.Type != "notifications.read" || len(p.Topics) != 1 || p.Topics[0] != "actor:"+alice.String() {
		t.Fatalf("pushed %s to %v, want notifications.read to alice's topic", p.Frame.Type, p.Topics)
	}
	if !slices.Equal(r.IDs, []int64{entries[1].ID}) || !r.ReadAt.Equal(first) || r.State != (State{Unread: 2, Version: 4}) {
		t.Errorf("read frame = %+v, want [%d] read at %s, 2 unread at version 4", r, entries[1].ID, first)
	}

	_, _, _ = s.MarkRead(ctx, alice, entries[1].ID) // already read
	quiet(t, frames)

	if _, err := s.MarkAllRead(ctx, alice); err != nil {
		t.Fatalf("MarkAllRead: %v", err)
	}
	r = next(t, frames).read(t)
	want := []int64{entries[2].ID, entries[0].ID} // ascending
	if !slices.Equal(r.IDs, want) || r.State != (State{Unread: 0, Version: 5}) {
		t.Errorf("read-all frame = %+v, want %v, none unread at version 5", r, want)
	}

	_, _ = s.MarkAllRead(ctx, alice) // nothing left unread
	quiet(t, frames)
}

// The guarantee a client relies on, under contention: concurrent changes to
// one inbox - arrivals for several recipients at once, single reads, read-all
// - are numbered 1, 2, 3... with no gap and no repeat, in the order they
// commit, and each pushed unread count is exactly the inbox at that version.
// Replaying the frames in version order must reproduce every count. Taking
// the actor's locks in a fixed order is also what keeps this from
// deadlocking; Postgres would fail a transaction if it did.
func TestConcurrentChangesAreNumberedInCommitOrder(t *testing.T) {
	s, frames := syncedStore(t)
	ctx := context.Background()
	alice, bob := uuid.New(), uuid.New()

	const arrivals = 40
	var wg sync.WaitGroup
	errs := make(chan error, 4*arrivals)
	for i := range arrivals {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Half the arrivals name both, in both orders.
			recipients := []uuid.UUID{alice}
			switch i % 4 {
			case 1:
				recipients = []uuid.UUID{alice, bob}
			case 3:
				recipients = []uuid.UUID{bob, alice}
			}
			if _, err := s.Deliver(ctx, uuid.New(), recipients, reply, time.Now()); err != nil {
				errs <- fmt.Errorf("Deliver: %w", err)
			}
		}()
		if i%5 == 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.MarkAllRead(ctx, alice); err != nil {
					errs <- fmt.Errorf("MarkAllRead: %w", err)
				}
			}()
		}
		if i%3 == 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				page, err := s.List(ctx, bob, true, 0, 1)
				if err != nil || len(page.Entries) == 0 {
					return
				}
				if _, _, err := s.MarkRead(ctx, bob, page.Entries[0].ID); err != nil {
					errs <- fmt.Errorf("MarkRead: %w", err)
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	final := map[uuid.UUID]State{alice: list(t, s, alice).State, bob: list(t, s, bob).State}

	// Every change was pushed; collect them per actor until each reaches its
	// final version.
	byActor := map[uuid.UUID][]pushed{}
	deadline := time.After(10 * time.Second)
	for got := 0; got < int(final[alice].Version+final[bob].Version); got++ {
		select {
		case p := <-frames:
			for _, actor := range []uuid.UUID{alice, bob} {
				if p.Topics[0] == "actor:"+actor.String() {
					byActor[actor] = append(byActor[actor], p)
				}
			}
		case <-deadline:
			t.Fatalf("received %d pushes, want %d", got, final[alice].Version+final[bob].Version)
		}
	}

	for actor, name := range map[uuid.UUID]string{alice: "alice", bob: "bob"} {
		pushes := byActor[actor]
		slices.SortFunc(pushes, func(a, b pushed) int {
			return int(a.state(t).Version - b.state(t).Version)
		})
		unread := int64(0)
		for i, p := range pushes {
			state := p.state(t)
			if state.Version != int64(i+1) {
				t.Fatalf("%s: versions %v are not 1..%d without gaps or repeats", name, versions(t, pushes), len(pushes))
			}
			switch p.Frame.Type {
			case "notification":
				unread++
			case "notifications.read":
				unread -= int64(len(p.read(t).IDs))
			}
			if state.Unread != unread {
				t.Fatalf("%s: at version %d the push says %d unread, but replaying the changes before it gives %d",
					name, state.Version, state.Unread, unread)
			}
		}
		if last := pushes[len(pushes)-1].state(t); last != final[actor] {
			t.Errorf("%s: the last push says %+v, the inbox says %+v", name, last, final[actor])
		}
	}
}

func versions(t *testing.T, pushes []pushed) []int64 {
	out := make([]int64, 0, len(pushes))
	for _, p := range pushes {
		out = append(out, p.state(t).Version)
	}
	return out
}

// At the cap, an arrival deletes the inbox's oldest entry while it holds the
// actor's lock; marking that same entry read locks its row. If marking read
// took the row before the actor's lock, each would wait for the other and
// Postgres would kill one as a deadlock. Marking read takes the actor's lock
// first, so they queue instead.
func TestReadingAtTheCapDoesNotDeadlockWithArrivals(t *testing.T) {
	s, db := newStore(t)
	ctx := context.Background()
	alice := uuid.New()
	if err := db.Exec(`
		INSERT INTO notifications (actor_id, event_id, kind, title, occurred_at)
		SELECT ?, gen_random_uuid(), 'k', 'old ' || n, now()
		FROM generate_series(1, ?) AS n ORDER BY n`, alice, MaxPerActor).Error; err != nil {
		t.Fatalf("seeding: %v", err)
	}
	var oldest []int64
	if err := db.Raw(`SELECT id FROM notifications WHERE actor_id = ? ORDER BY id LIMIT 60`, alice).Scan(&oldest).Error; err != nil {
		t.Fatalf("reading ids: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2*len(oldest))
	for _, id := range oldest {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, _, err := s.MarkRead(ctx, alice, id); err != nil {
				errs <- fmt.Errorf("MarkRead(%d): %w", id, err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.Deliver(ctx, uuid.New(), []uuid.UUID{alice}, reply, time.Now()); err != nil {
				errs <- fmt.Errorf("Deliver: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	var n int64
	db.Raw(`SELECT count(*) FROM notifications WHERE actor_id = ?`, alice).Scan(&n)
	if n != MaxPerActor {
		t.Errorf("inbox holds %d, want %d", n, MaxPerActor)
	}
	state := list(t, s, alice).State
	if state.Unread != int64(countUnread(t, db, alice)) {
		t.Errorf("state says %d unread, the table %d", state.Unread, countUnread(t, db, alice))
	}
}

func countUnread(t *testing.T, db *gorm.DB, actor uuid.UUID) int {
	t.Helper()
	var n int64
	if err := db.Raw(`SELECT count(*) FROM notifications WHERE actor_id = ? AND read_at IS NULL`, actor).Scan(&n).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	return int(n)
}
