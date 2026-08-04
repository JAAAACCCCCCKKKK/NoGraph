package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// healthRoutes mounts the healthcheck sub-router using chi's Route:
//
//	Route(pattern string, fn func(r Router)) Router
func (s *Server) healthRoutes(r chi.Router) {
	r.Route("/", func(r chi.Router) {
		// GET / -> 200 {"status":"ok"}
		r.Get("/", s.handleHealth)
	})
}

// handleHealth is the healthcheck endpoint: GET / -> 200 {"status":"ok"}.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
