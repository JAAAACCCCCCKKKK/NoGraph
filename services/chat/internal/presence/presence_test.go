package presence

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// tracker returns a Tracker on an in-memory Redis with a clock the test
// controls.
func tracker(t *testing.T) (*Tracker, *time.Time) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	now := time.Now()
	tr := New(rdb)
	tr.now = func() time.Time { return now }
	return tr, &now
}

func online(t *testing.T, tr *Tracker, actor uuid.UUID) bool {
	t.Helper()
	got, err := tr.Online(context.Background(), []uuid.UUID{actor})
	if err != nil {
		t.Fatalf("Online: %v", err)
	}
	return got[actor]
}

func TestOnlineFollowsFirstAndLastConnection(t *testing.T) {
	tr, _ := tracker(t)
	ctx := context.Background()
	actor := uuid.New()

	if online(t, tr, actor) {
		t.Fatal("online before any connection")
	}

	if came, err := tr.Touch(ctx, actor, "c1"); err != nil || !came {
		t.Fatalf("first connection: cameOnline = %v, err = %v; want true", came, err)
	}
	if came, _ := tr.Touch(ctx, actor, "c2"); came {
		t.Error("a second connection reported the actor as coming online again")
	}
	// A heartbeat is a Touch of a connection already counted.
	if came, _ := tr.Touch(ctx, actor, "c1"); came {
		t.Error("a heartbeat reported the actor as coming online again")
	}

	if went, err := tr.Remove(ctx, actor, "c1"); err != nil || went {
		t.Fatalf("closing one of two: wentOffline = %v, err = %v; want false", went, err)
	}
	if !online(t, tr, actor) {
		t.Error("offline while a connection is still open")
	}
	if went, _ := tr.Remove(ctx, actor, "c2"); !went {
		t.Error("closing the last connection did not report going offline")
	}
	if online(t, tr, actor) {
		t.Error("online after the last connection closed")
	}
}

// A replica that dies never calls Remove. Its connections must age out on
// their own.
func TestUnrenewedConnectionsAgeOut(t *testing.T) {
	tr, now := tracker(t)
	ctx := context.Background()
	actor := uuid.New()

	if _, err := tr.Touch(ctx, actor, "crashed"); err != nil {
		t.Fatalf("Touch: %v", err)
	}

	*now = now.Add(TTL - time.Second)
	if !online(t, tr, actor) {
		t.Fatal("aged out before the TTL")
	}

	*now = now.Add(2 * time.Second)
	if online(t, tr, actor) {
		t.Fatal("still online after the TTL with no renewal")
	}
	// And the next connection is a fresh arrival, not a second socket.
	if came, _ := tr.Touch(ctx, actor, "new"); !came {
		t.Error("a connection after the stale one aged out did not count as coming online")
	}
}

func TestRenewalKeepsAConnectionAlive(t *testing.T) {
	tr, now := tracker(t)
	ctx := context.Background()
	actor := uuid.New()

	for range 5 {
		if _, err := tr.Touch(ctx, actor, "c1"); err != nil {
			t.Fatalf("Touch: %v", err)
		}
		*now = now.Add(TTL / 2)
	}
	if !online(t, tr, actor) {
		t.Error("a connection renewed every half TTL aged out")
	}
}

func TestOnlineAnswersABatch(t *testing.T) {
	tr, _ := tracker(t)
	ctx := context.Background()
	a, b, c := uuid.New(), uuid.New(), uuid.New()

	for _, actor := range []uuid.UUID{a, c} {
		if _, err := tr.Touch(ctx, actor, "c"); err != nil {
			t.Fatalf("Touch: %v", err)
		}
	}
	got, err := tr.Online(ctx, []uuid.UUID{a, b, c})
	if err != nil {
		t.Fatalf("Online: %v", err)
	}
	if !got[a] || got[b] || !got[c] || len(got) != 2 {
		t.Errorf("online = %v, want a and c only", got)
	}

	if got, err := tr.Online(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("empty batch: %v, %v", got, err)
	}
}
