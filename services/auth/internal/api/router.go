// Package api assembles the HTTP surface. It owns the root router and the
// cross-cutting middleware, and delegates every endpoint to a feature package
// under internal/api/.
package api

import (
	"net/http"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/docs"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/realip"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Server wires together dependencies shared across HTTP handlers.
type Server struct {
	DB  *gorm.DB
	Cfg *config.Config
	// Redis backs rate-limit and auth-cache state (see internal/config's
	// RedisURL, which is required). Must be non-nil: neither has an
	// in-process fallback.
	Redis redis.Cmdable

	// Toucher buffers last_used_at writes off the request path. Optional:
	// NewRouter builds one from DB when this is nil. Supply one to keep a
	// handle on it, which is what lets the process drain the last batch at
	// shutdown - see cmd/server.
	Toucher *authz.Toucher

	// Auth is the /auth feature handler. Optional: NewRouter builds one when
	// this is nil. Supply one to share it with the gRPC server, so both
	// transports verify through the same miss cache - see cmd/server.
	Auth *auth.Handler
}

// NewRouter builds the application router and mounts every feature package.
//
// Feature packages each expose a Handler with a Routes(chi.Router) method, so
// adding an area means constructing it here and adding one line — the same
// sub-router-per-area convention as before, now enforced by package boundaries.
func NewRouter(s *Server) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	// Every request is counted, whatever answers it: ahead of everything that
	// can, so that a preflight, a 429 or a recovered panic is counted with
	// the status it got.
	r.Use(metrics.HTTP)
	// The client's address, for the rate limiter and the request log. A
	// forwarding header counts only from a proxy in TRUSTED_PROXIES.
	r.Use(realip.Middleware(s.Cfg.TrustedProxies))
	// CORS runs before Logger so preflights are logged like any other request.
	r.Use(s.cors)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	toucher := s.Toucher
	if toucher == nil {
		toucher = authz.NewToucher(s.DB)
	}

	healthz := health.New(s.DB, s.Redis)
	authH := s.Auth
	if authH == nil {
		authH = auth.New(s.DB, s.Cfg, s.Redis, toucher)
	}

	// The orchestrator's probes are mounted before the rate limiter and are
	// the only routes exempt from it. A throttled probe is indistinguishable
	// from a dead replica, so a burst of ordinary traffic could otherwise get
	// a healthy process restarted or drained. /readyz pays for the exemption
	// by caching its dependency checks; see internal/api/health.
	healthz.Probes(r)

	// /auth/verify gets its own budget, for a different reason: it is not
	// user-facing traffic at all. It is unauthenticated by design, so it
	// always keys on IP - and the IP is a downstream service fronting every
	// end user it serves, calling here once per inbound request because that
	// is what this API tells it to do. Metered against the budget below it
	// would throttle a service by how popular it is, starve any sibling
	// service sharing an egress IP, and spend the user-facing budget of
	// whatever else runs on that address. See config.VerifyRateLimitRPS.
	//
	// The distinct Scope is load-bearing: without it this bucket and the one
	// below would be the same Redis key for the same IP.
	r.Group(func(r chi.Router) {
		r.Use(ratelimit.Limit(ratelimit.Config{
			Scope:             "verify",
			RequestsPerSecond: s.Cfg.VerifyRateLimitRPS,
			Burst:             s.Cfg.VerifyRateLimitBurst,
			Redis:             s.Redis,
		}))

		authH.VerifyRoutes(r)
	})

	// Everything else shares one budget.
	r.Group(func(r chi.Router) {
		r.Use(ratelimit.Limit(ratelimit.Config{
			RequestsPerSecond: s.Cfg.RateLimitRPS,
			Burst:             s.Cfg.RateLimitBurst,
			Redis:             s.Redis,
		}))

		healthz.Routes(r)
		docs.New().Routes(r)
		authH.Routes(r)
	})

	return r
}
