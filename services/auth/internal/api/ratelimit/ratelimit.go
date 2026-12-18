// Package ratelimit throttles requests per client so a single caller cannot
// exhaust server capacity. It follows the authz package's factory pattern:
// Limit takes its dependencies (here, just config) and returns standard chi
// middleware, so it can be mounted globally in router.go or nested inside a
// specific route group for a different budget.
//
// State always lives in Redis (see redis_store.go), so the budget is
// enforced consistently across every replica of this service. Redis is a
// hard dependency of this package - there is no in-process fallback - so
// Config.Redis must be set; see internal/config's RedisURL, which is a
// required variable for exactly this reason.
package ratelimit

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/redis/go-redis/v9"
)

// store is the bucket backend a Limit middleware draws on. redisStore is the
// only implementation; the interface exists to keep Limit's wiring separate
// from redisStore's Redis-specific details.
type store interface {
	// allow reports whether the request for key may proceed, and if not, how
	// long the caller should wait before retrying.
	allow(key string) (bool, time.Duration)
}

// Config controls one Limit middleware's budget and bookkeeping.
type Config struct {
	// Scope namespaces this middleware's buckets in Redis, and is what makes
	// "each Limit owns an independent bucket" true rather than aspirational.
	// Two Limits without it derive the same Redis key whenever they derive
	// the same rate-limit key, so their budgets silently merge and whichever
	// script runs last writes the bucket - which is exactly what happens to
	// two unauthenticated route groups metering the same IP.
	//
	// Optional. Empty keeps the un-namespaced keyspace the global limiter has
	// always used, so mounting one Limit needs no ceremony.
	Scope string

	// RequestsPerSecond is the sustained rate allowed per key.
	RequestsPerSecond float64
	// Burst is the number of requests a key may make instantaneously before
	// being throttled.
	Burst int
	// IdleTTL is how long a key's limiter is kept after its last request
	// before being evicted, bounding memory from many distinct IPs/users.
	// Zero uses a 10-minute default. Becomes that key's Redis TTL.
	IdleTTL time.Duration

	// Redis backs this Limit's state, so the budget is shared across every
	// replica of this service. Required: Limit panics if it is nil, since
	// this package has no in-process fallback to fall back to.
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
// independent bucket of state as long as the budgets that must not merge
// carry distinct Config.Scope values; call it once per desired budget (e.g.
// once globally in router.go, optionally again inside a route group needing
// its own).
//
// State lives in Redis, shared by every replica using the same
// client/keyspace. Limit panics if cfg.Redis is nil - a missing Redis client
// is a wiring/config bug, not a condition to silently degrade from.
func Limit(cfg Config) func(http.Handler) http.Handler {
	cfg = cfg.withDefaults()

	if cfg.Redis == nil {
		panic("ratelimit: Config.Redis is required; there is no in-process fallback")
	}
	st := newRedisStore(cfg.Redis, cfg)
	rejected := metrics.RateLimitRejections.WithLabelValues(cfg.scopeLabel())

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed, retryAfter := st.allow(cfg.scoped(keyFor(r)))
			if !allowed {
				rejected.Inc()
				WriteRateLimited(w, retryAfter)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// scoped qualifies a rate-limit key with this middleware's scope, so budgets
// mounted side by side never draw on one another's bucket.
func (c Config) scoped(key string) string {
	if c.Scope == "" {
		return key
	}
	return c.Scope + ":" + key
}

// scopeLabel names this middleware's budget in its metrics: its Scope, or
// "default" for the un-namespaced one.
func (c Config) scopeLabel() string {
	if c.Scope == "" {
		return "default"
	}
	return c.Scope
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
