// Package api assembles the HTTP surface. It owns the root router and the
// cross-cutting middleware, and delegates every endpoint to a feature package
// under internal/api/.
package api

import (
	"net/http"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/docs"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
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
}

// NewRouter builds the application router and mounts every feature package.
//
// Feature packages each expose a Handler with a Routes(chi.Router) method, so
// adding an area means constructing it here and adding one line — the same
// sub-router-per-area convention as before, now enforced by package boundaries.
func NewRouter(s *Server) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	// CORS runs before Logger so preflights are logged like any other request.
	r.Use(s.cors)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	healthz := health.New(s.DB, s.Redis)

	// The orchestrator's probes are mounted before the rate limiter and are
	// the only routes exempt from it. A throttled probe is indistinguishable
	// from a dead replica, so a burst of ordinary traffic could otherwise get
	// a healthy process restarted or drained. /readyz pays for the exemption
	// by caching its dependency checks; see internal/api/health.
	healthz.Probes(r)

	// Everything else shares one budget.
	r.Group(func(r chi.Router) {
		r.Use(ratelimit.Limit(ratelimit.Config{
			RequestsPerSecond: s.Cfg.RateLimitRPS,
			Burst:             s.Cfg.RateLimitBurst,
			Redis:             s.Redis,
		}))

		healthz.Routes(r)
		docs.New().Routes(r)
		auth.New(s.DB, s.Cfg, s.Redis).Routes(r)
	})

	return r
}
