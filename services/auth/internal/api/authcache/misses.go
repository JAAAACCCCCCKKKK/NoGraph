package authcache

import (
	"sync"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
)

// MissCache remembers hashes that name no token at all, so the second caller
// to ask about one is answered without a database read.
//
// This is the negative half of this package, and it is deliberately built
// unlike the positive half above.
//
// # Why it is safe to cache at all
//
// A cached "yes" can go stale — a token gets revoked, suspended, deleted —
// which is why Set carries a TTL and why Invalidate, Delete and Suspend exist
// to correct entries the moment moderation happens. A cached "no" cannot. A
// hash that matches no row today cannot come to match one tomorrow: tokens are
// only ever minted from 32 bytes of fresh randomness (see srv/auth.newSecret),
// so nobody can arrange for a future token to hash to a digest they asked
// about earlier. There is nothing here to invalidate and nothing to go stale,
// which is what makes everything below permissible.
//
// # Why it is in process rather than in Redis
//
// Every other piece of cache state in this service lives in Redis so replicas
// agree. This one must not, for two reasons that both come back to the same
// fact: its keys are chosen by whoever is calling, and /auth/verify is
// unauthenticated.
//
//   - Redis is shared with the rate limiter and with the positive entries
//     above. Letting an anonymous caller mint keys there means letting them
//     push *those* out under any maxmemory policy — turning a memory-growth
//     nuisance into an attack on the state that keeps the service standing up.
//     A bound that lives in this process can be enforced by construction.
//   - Consistency across replicas is the whole reason the positive cache pays
//     for a round trip, and a negative answer needs none: it can never be
//     wrong, so a replica that has not seen a hash simply does one query and
//     learns. That also makes a repeat miss *cheaper* than a hit, which is the
//     point — the miss path is the one an attacker controls.
//
// # How the bound works
//
// Two generations. Everything is written into current; when current fills, it
// becomes previous and a fresh current is started, dropping whatever previous
// held. So the cache holds at most 2*capacity hashes, always, whatever is
// thrown at it — no eviction bookkeeping, no LRU list, no timer, and no way
// for a flood of distinct digests to grow it past that. A hash found in
// previous is moved into current, through the same full-or-stale check as
// Add, so entries that keep being asked about survive rotations and only cold
// ones age out - and current never holds more than capacity, however the
// writes and the promotions interleave.
//
// Generations also rotate on age, so a server that goes quiet lets its memory
// go rather than holding the last flood forever.
//
// The mutex is held for map operations only, never across a database call or a
// Redis round trip. That distinction is the entire difference between a cache
// that serializes a service and one that does not.
//
// The zero value is not usable; build one with NewMissCache. A nil *MissCache
// is usable and simply remembers nothing, matching the rest of this package.
type MissCache struct {
	capacity int
	maxAge   time.Duration

	mu       sync.Mutex
	current  map[string]struct{}
	previous map[string]struct{}
	rotated  time.Time
}

var (
	negativeHits   = metrics.TokenCacheLookups.WithLabelValues("negative", "hit")
	negativeMisses = metrics.TokenCacheLookups.WithLabelValues("negative", "miss")
)

const (
	// defaultMissCapacity bounds one generation, so the cache holds at most
	// twice this many hashes. At 64 bytes of hex per key that is a few
	// megabytes at the ceiling - small enough to be uninteresting, large
	// enough that ordinary traffic never rotates.
	defaultMissCapacity = 16384

	// defaultMissMaxAge bounds how long a generation lives when it never
	// fills, so an idle process releases what a burst left behind.
	defaultMissMaxAge = 5 * time.Minute
)

// NewMissCache builds a MissCache holding at most 2*capacity hashes.
// capacity <= 0 uses the default.
func NewMissCache(capacity int) *MissCache {
	if capacity <= 0 {
		capacity = defaultMissCapacity
	}
	return &MissCache{
		capacity: capacity,
		maxAge:   defaultMissMaxAge,
		current:  make(map[string]struct{}),
		previous: make(map[string]struct{}),
		rotated:  time.Now(),
	}
}

// Has reports whether this hash is known to name no token. False means "ask
// the database" — never "a token exists" — so a nil cache, a rotated-out
// entry and a hash never seen before are all the same answer. Each answer is
// counted (see metrics.TokenCacheLookups), except a nil cache's.
func (m *MissCache) Has(hash string) (known bool) {
	if m == nil {
		return false
	}
	defer func() {
		if known {
			negativeHits.Inc()
		} else {
			negativeMisses.Inc()
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.current[hash]; ok {
		return true
	}
	if _, ok := m.previous[hash]; ok {
		// Promote, so a hash that keeps being asked about outlives the
		// generation it was first recorded in. A move, making room first as
		// Add does: copied into a full current, promotions took it past its
		// capacity, and the next rotation carried the excess into previous,
		// so a caller asking about every old hash each generation grew the
		// cache by a generation's worth each time round.
		delete(m.previous, hash)
		m.rotateIfNeededLocked()
		m.current[hash] = struct{}{}
		return true
	}
	return false
}

// Add records that this hash names no token. Safe to call repeatedly.
func (m *MissCache) Add(hash string) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.rotateIfNeededLocked()
	m.current[hash] = struct{}{}
}

// Forget drops a hash, so the next question about it reaches the database.
//
// Nothing needs this for correctness — see the type's comment on why a
// negative answer cannot go stale — but issueToken calls it as the hashes of
// newly minted tokens go by, so the invariant is enforced here rather than
// only argued from the size of the random space.
func (m *MissCache) Forget(hash string) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.current, hash)
	delete(m.previous, hash)
}

// Len reports how many hashes are held across both generations. For tests and
// for reasoning about the bound; nothing in the request path reads it.
func (m *MissCache) Len() int {
	if m == nil {
		return 0
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.current) + len(m.previous)
}

// rotateIfNeededLocked retires the older generation once current is full or
// stale. The caller must hold m.mu.
func (m *MissCache) rotateIfNeededLocked() {
	if len(m.current) < m.capacity && time.Since(m.rotated) < m.maxAge {
		return
	}
	m.previous = m.current
	m.current = make(map[string]struct{})
	m.rotated = time.Now()
}
