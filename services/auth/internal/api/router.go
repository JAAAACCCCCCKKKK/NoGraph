package api

import (
	"encoding/json"
	"github.com/JAAAACCCCCCKKKK/nograph/internal/config"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"gorm.io/gorm"
)

// Server wires together dependencies shared across HTTP handlers.
type Server struct {
	DB  *gorm.DB
	Cfg *config.Config
}

// NewRouter builds the application router and registers all API endpoints.
func NewRouter(s *Server) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	// CORS runs before Logger so preflights are logged like any other request.
	r.Use(s.cors)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Healthcheck sub-router (see health.go)
	s.healthRoutes(r)

	// Authentication sub-router (see auth.go)
	s.authRoutes(r)

	return r
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
