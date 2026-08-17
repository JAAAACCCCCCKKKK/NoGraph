package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// entry pairs a per-key limiter with when it was last used, so idle keys can
// be evicted.
type entry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// memoryStore holds one token-bucket limiter per key, in process memory. It
// is safe for concurrent use; every request path takes the same mutex
// briefly. It implements store; see redisStore for the shared-state variant
// used when Config.Redis is set.
type memoryStore struct {
	mu      sync.Mutex
	entries map[string]*entry
	cfg     Config
	now     func() time.Time // overridable in tests
}

func newMemoryStore(cfg Config) *memoryStore {
	return &memoryStore{
		entries: make(map[string]*entry),
		cfg:     cfg,
		now:     time.Now,
	}
}

// allow reports whether the request for key may proceed. When it may not,
// the returned duration is how long the caller should wait before retrying,
// computed from the limiter's own reservation so it reflects the real time
// to the next available token rather than a rough estimate.
func (s *memoryStore) allow(key string) (bool, time.Duration) {
	s.mu.Lock()
	e, ok := s.entries[key]
	if !ok {
		e = &entry{limiter: rate.NewLimiter(rate.Limit(s.cfg.RequestsPerSecond), s.cfg.Burst)}
		s.entries[key] = e
	}
	now := s.now()
	e.lastSeen = now
	limiter := e.limiter
	s.mu.Unlock()

	// Reserve (not Allow) so a rejection can report an exact Retry-After.
	// Reserve always provisionally consumes a token; Cancel gives it back
	// when we decide not to admit the request, so a burst of rejected
	// requests does not itself drain the bucket.
	res := limiter.ReserveN(now, 1)
	if !res.OK() {
		return false, s.cfg.IdleTTL // pathological config (burst 0); reject
	}
	if delay := res.DelayFrom(now); delay > 0 {
		res.CancelAt(now)
		return false, delay
	}
	return true, 0
}

// sweep evicts keys idle for longer than cfg.IdleTTL, bounding memory growth
// from many distinct IPs/users over the process's lifetime.
func (s *memoryStore) sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, e := range s.entries {
		if now.Sub(e.lastSeen) > s.cfg.IdleTTL {
			delete(s.entries, key)
		}
	}
}

// sweepLoop runs sweep on a ticker until the process exits. One goroutine per
// Limit(...) call, for the process's lifetime - acceptable since Limit is
// meant to be called a small, fixed number of times at startup (router.go),
// not per-request.
func (s *memoryStore) sweepLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for now := range ticker.C {
		s.sweep(now)
	}
}

func sweepInterval(cfg Config) time.Duration {
	interval := cfg.IdleTTL / 2
	const min = 30 * time.Second
	if interval < min {
		interval = min
	}
	return interval
}
