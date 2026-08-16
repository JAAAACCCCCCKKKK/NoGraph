// Package health serves the liveness endpoint.
package health

import (
	"net/http"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/api/httpx"
	"github.com/go-chi/chi/v5"
)

// Handler serves the healthcheck. It holds no dependencies: the check
// deliberately does not touch the database, so it reports whether the process
// is serving rather than whether every downstream is well.
type Handler struct{}

// New builds the handler.
func New() *Handler { return &Handler{} }

// Routes mounts the healthcheck sub-router using chi's Route:
//
//	Route(pattern string, fn func(r Router)) Router
func (h *Handler) Routes(r chi.Router) {
	r.Route("/", func(r chi.Router) {
		// GET / -> 200 {"status":"ok"}
		r.Get("/", h.handleHealth)
	})
}

// handleHealth is the healthcheck endpoint: GET / -> 200 {"status":"ok"}.
func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
		"name":   "nograph",
		"auth":   "/auth/{provider}/issue",
		"doc":    "/docs",
	})
}
