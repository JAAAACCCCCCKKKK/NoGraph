// Package ratelimit throttles requests per client so a single caller cannot
// exhaust server capacity. It follows the authz package's factory pattern:
// Limit takes its dependencies (here, just config) and returns standard chi
// middleware, so it can be mounted globally in router.go or nested inside a
// specific route group for a different budget.
//
// Limits are held in memory, per process, by default - which means they
// reset on restart and are NOT shared across replicas. Setting Config.Redis
// switches to a Redis-backed store instead (see redis_store.go), so the
// budget is enforced consistently across every replica; the Config/Limit
// surface is unchanged either way.
package ratelimit

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/redis/go-redis/v9"
)

// store is the bucket backend a Limit middleware draws on. memoryStore
// (default) and redisStore are the two implementations.
type store interface {
	// allow reports whether the request for key may proceed, and if not, how
	// long the caller should wait before retrying.
	allow(key string) (bool, time.Duration)
}

// Config controls one Limit middleware's budget and bookkeeping.
type Config struct {
	// RequestsPerSecond is the sustained rate allowed per key.
	RequestsPerSecond float64
	// Burst is the number of requests a key may make instantaneously before
	// being throttled.
	Burst int
	// IdleTTL is how long a key's limiter is kept after its last request
	// before being evicted, bounding memory from many distinct IPs/users.
	// Zero uses a 10-minute default. With Redis it becomes that key's TTL.
	IdleTTL time.Duration

	// Redis, if set, backs this Limit's state with Redis instead of an
	// in-process map, so the budget is shared across every replica of this
	// service. Nil (the default) keeps state in process memory.
	Redis redis.Cmdable
}

func (c Config) withDefaults() Config {
	if c.RequestsPerSecond <= 0 {
		c.RequestsPerSecond = 5
	}
	if c.Burst <= 0 {
		c.Burst = 20
	}
	if c.IdleTTL <= 0 {
		c.IdleTTL = 10 * time.Minute
	}
	return c
}

// Limit builds middleware that rejects a key's requests once it exceeds cfg.
// The key is the authenticated user's ID when authz.RequireAuth has already
// run earlier in the chain (i.e. this is mounted inside a protected route
// group), otherwise the caller's IP address. Each call to Limit owns an
// independent bucket of state; call it once per desired budget (e.g. once
// globally in router.go, optionally again inside a stricter route group).
//
// With cfg.Redis unset, that state is an in-process map plus a background
// sweep goroutine for the life of the process. With cfg.Redis set, state
// lives in Redis instead and is shared by every replica using the same
// client/keyspace.
func Limit(cfg Config) func(http.Handler) http.Handler {
	cfg = cfg.withDefaults()

	var st store
	if cfg.Redis != nil {
		st = newRedisStore(cfg.Redis, cfg)
	} else {
		ms := newMemoryStore(cfg)
		go ms.sweepLoop(sweepInterval(cfg))
		st = ms
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed, retryAfter := st.allow(keyFor(r))
			if !allowed {
				WriteRateLimited(w, retryAfter)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// keyFor picks the rate-limit bucket for a request.
func keyFor(r *http.Request) string {
	if user, ok := authz.UserFromContext(r.Context()); ok {
		return "user:" + user.ID.String()
	}
	return "ip:" + clientIP(r)
}

// clientIP reads the host portion of RemoteAddr, which middleware.RealIP
// (mounted before this in router.go) has already rewritten to the real
// client address.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// WriteRateLimited emits the 429 used whenever a caller exceeds its budget,
// advertising how soon a retry may succeed.
func WriteRateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	httpx.WriteError(w, http.StatusTooManyRequests, "rate limit exceeded, retry later")
}
