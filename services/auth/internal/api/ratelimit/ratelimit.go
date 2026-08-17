// Package ratelimit throttles requests per client so a single caller cannot
// exhaust server capacity. It follows the authz package's factory pattern:
// Limit takes its dependencies (here, just config) and returns standard chi
// middleware, so it can be mounted globally in router.go or nested inside a
// specific route group for a different budget.
//
// Limits are held in memory, per process. That means they reset on restart
// and are NOT shared across replicas if this app is ever horizontally scaled
// - a known limitation. Moving to a shared store (e.g. Redis-backed token
// buckets) would preserve this package's Config/Limit surface; only the
// store implementation underneath would change.
package ratelimit

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
)

// Config controls one Limit middleware's budget and bookkeeping.
type Config struct {
	// RequestsPerSecond is the sustained rate allowed per key.
	RequestsPerSecond float64
	// Burst is the number of requests a key may make instantaneously before
	// being throttled.
	Burst int
	// IdleTTL is how long a key's limiter is kept after its last request
	// before being evicted, bounding memory from many distinct IPs/users.
	// Zero uses a 10-minute default.
	IdleTTL time.Duration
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
// independent bucket of state and a background sweep goroutine for the life
// of the process; call it once per desired budget (e.g. once globally in
// router.go, optionally again inside a stricter route group).
func Limit(cfg Config) func(http.Handler) http.Handler {
	cfg = cfg.withDefaults()
	st := newStore(cfg)
	go st.sweepLoop(sweepInterval(cfg))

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
