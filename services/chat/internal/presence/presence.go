// Package presence tracks which actors have a socket open.
//
// State lives in Redis, so the answer is the same whichever replica is asked
// and whichever replica holds the socket. Each actor has a sorted set of their
// open connections, scored by when each one's claim expires. A connection
// renews its claim on every heartbeat and removes it on close; a replica that
// dies without closing anything simply stops renewing, and its connections age
// out. Nothing has to notice the crash for presence to become correct again.
package presence

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const keyPrefix = "chat:presence:"

// TTL is how long a connection's claim lasts without renewal. It must exceed
// the socket heartbeat interval with room for a late one.
const TTL = 60 * time.Second

// Tracker reads and writes presence.
type Tracker struct {
	rdb redis.Cmdable
	// now is replaceable so tests can age a claim without waiting for it.
	now func() time.Time
}

// New builds a Tracker.
func New(rdb redis.Cmdable) *Tracker {
	return &Tracker{rdb: rdb, now: time.Now}
}

func key(actor uuid.UUID) string { return keyPrefix + actor.String() }

// Touch records that connID, belonging to actor, is open. It reports whether
// the actor had no live connection before this call - that is, whether they
// just came online.
func (t *Tracker) Touch(ctx context.Context, actor uuid.UUID, connID string) (cameOnline bool, err error) {
	now := t.now()
	k := key(actor)

	var live *redis.IntCmd
	_, err = t.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		// Expired claims go first, so the count below is of live ones only.
		p.ZRemRangeByScore(ctx, k, "-inf", score(now))
		live = p.ZCard(ctx, k)
		p.ZAdd(ctx, k, redis.Z{Score: float64(now.Add(TTL).UnixMilli()), Member: connID})
		// The key outlives its last claim only briefly; without this an actor
		// who never returns would leave an empty-but-present key forever.
		p.Expire(ctx, k, 2*TTL)
		return nil
	})
	if err != nil {
		return false, err
	}
	return live.Val() == 0, nil
}

// Remove records that connID has closed. It reports whether that was the
// actor's last live connection - that is, whether they just went offline.
func (t *Tracker) Remove(ctx context.Context, actor uuid.UUID, connID string) (wentOffline bool, err error) {
	k := key(actor)

	var live *redis.IntCmd
	_, err = t.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.ZRem(ctx, k, connID)
		p.ZRemRangeByScore(ctx, k, "-inf", score(t.now()))
		live = p.ZCard(ctx, k)
		return nil
	})
	if err != nil {
		return false, err
	}
	return live.Val() == 0, nil
}

// Online reports which of the given actors have a live connection.
func (t *Tracker) Online(ctx context.Context, actors []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(actors))
	if len(actors) == 0 {
		return out, nil
	}

	// Counted by score rather than by cardinality, so a claim that has
	// expired but not yet been swept does not read as online.
	after := "(" + score(t.now())
	counts := make([]*redis.IntCmd, len(actors))
	_, err := t.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, actor := range actors {
			counts[i] = p.ZCount(ctx, key(actor), after, "+inf")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	for i, actor := range actors {
		if counts[i].Val() > 0 {
			out[actor] = true
		}
	}
	return out, nil
}

func score(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }
