// Package api assembles the HTTP surface. It owns the root router and the
// cross-cutting middleware, and delegates every endpoint to a feature package
// under internal/api/.
package api

import (
	"net/http"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/docs"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/config"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"gorm.io/gorm"
)

// Server wires together dependencies shared across HTTP handlers.
type Server struct {
	DB  *gorm.DB
	Cfg *config.Config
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
	r.Use(ratelimit.Limit(ratelimit.Config{
		RequestsPerSecond: s.Cfg.RateLimitRPS,
		Burst:             s.Cfg.RateLimitBurst,
	}))

	health.New().Routes(r)
	docs.New().Routes(r)
	auth.New(s.DB, s.Cfg).Routes(r)

	return r
}
