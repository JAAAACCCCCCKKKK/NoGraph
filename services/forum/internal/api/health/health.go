// Package health serves the liveness and readiness endpoints.
//
// The two answer different questions and an orchestrator uses them
// differently. Liveness ("is this process serving?") must not touch a
// dependency: a database outage that failed the liveness probe would have
// Kubernetes restart every replica, turning a recoverable outage into a crash
// loop. Readiness ("can this replica do useful work right now?") is the one
// that checks Postgres and Redis, because a replica that cannot reach either
// can serve nothing but this endpoint and should be taken out of the load
// balancer until it can.
package health

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Version is the build identity reported by every endpoint here, so an
// operator can tell which build a replica is running without shelling into it.
// Set it at link time:
//
//	go build -ldflags "-X github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/health.Version=$(git rev-parse --short HEAD)"
var Version = "dev"

// Name is the service name reported by the service card.
const Name = "nograph-forum"

// probeTimeout bounds one dependency check. A probe that hangs as long as the
// orchestrator's own timeout is indistinguishable from a failed one, so the
// check gives up first and reports a clear answer.
const probeTimeout = 2 * time.Second

// readyCacheTTL is how long a readiness result is reused.
//
// /readyz is deliberately exempt from the rate limiter (see internal/api's
// NewRouter) so a probe can never be throttled into reporting a healthy
// replica as unready. That exemption would otherwise make it the one unmetered
// endpoint that reaches the database, so results are cached: under a flood the
// dependencies see at most one check per TTL, while a real probe interval of a
// second or more still gets a fresh answer nearly every time.
const readyCacheTTL = time.Second

// Handler serves the health endpoints. It holds the dependencies readiness
// reports on; liveness ignores them by design.
type Handler struct {
	db    *gorm.DB
	redis redis.Cmdable

	mu      sync.Mutex
	cached  readiness
	freshAt time.Time
}

// New builds the handler. A nil dependency is allowed and reports that
// dependency as failing, which is the honest answer for a replica wired
// without one.
func New(db *gorm.DB, rdb redis.Cmdable) *Handler {
	return &Handler{db: db, redis: rdb}
}

// Routes mounts the endpoints that carry a normal request budget.
//
// Only the service card lives here. The probes are mounted separately by
// Probes so they can sit outside the rate limiter; splitting them is the whole
// reason this package has two mount methods.
func (h *Handler) Routes(r chi.Router) {
	r.Route("/", func(r chi.Router) {
		// GET / -> 200 service card
		r.Get("/", h.handleRoot)
	})
}

// Probes mounts the liveness and readiness endpoints. Mount this outside the
// rate-limit middleware: a throttled probe reads as a dead replica, and an
// orchestrator would restart or drain a process that was serving perfectly.
func (h *Handler) Probes(r chi.Router) {
	r.Get("/healthz", h.handleLive)
	r.Get("/readyz", h.handleReady)
}

// handleRoot is the service card: GET / -> 200. It names the service and
// points at the two things a newcomer needs, and like liveness it touches no
// dependency.
func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"name":    Name,
		"version": Version,
		"ws":      "/ws",
	})
}

// handleLive is the liveness probe: GET /healthz -> 200 while the process is
// serving. It deliberately performs no I/O, so it answers under load and
// during a dependency outage alike.
func (h *Handler) handleLive(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"version": Version,
	})
}

// handleReady is the readiness probe: GET /readyz -> 200 when every dependency
// answers, 503 otherwise.
func (h *Handler) handleReady(w http.ResponseWriter, r *http.Request) {
	result := h.readiness(r.Context())

	status := http.StatusOK
	if !result.ok {
		status = http.StatusServiceUnavailable
	}
	httpx.WriteJSON(w, status, result.body())
}

// readiness is one readiness verdict.
type readiness struct {
	ok       bool
	database string
	redis    string
}

// body renders the verdict for the wire.
//
// Checks report "ok" or "failed" and never the underlying error: this endpoint
// is unauthenticated, and a driver error names hosts, ports and sometimes
// credentials. The detail goes to the log, where an operator can read it and a
// stranger cannot.
func (r readiness) body() map[string]any {
	status := "ready"
	if !r.ok {
		status = "not ready"
	}
	return map[string]any{
		"status":  status,
		"version": Version,
		"checks": map[string]string{
			"database": r.database,
			"redis":    r.redis,
		},
	}
}

// readiness runs the checks, reusing a recent result within readyCacheTTL.
func (h *Handler) readiness(ctx context.Context) readiness {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.freshAt.IsZero() && time.Since(h.freshAt) < readyCacheTTL {
		return h.cached
	}

	result := readiness{
		database: probeResult("database", h.checkDatabase(ctx)),
		redis:    probeResult("redis", h.checkRedis(ctx)),
	}
	result.ok = result.database == "ok" && result.redis == "ok"

	h.cached, h.freshAt = result, time.Now()
	return result
}

// probeResult reduces a check to its wire value, logging the reason a replica
// is reporting itself unready - otherwise the failure would be visible only as
// a 503 with no cause recorded anywhere.
func probeResult(name string, err error) string {
	if err != nil {
		log.Printf("health: %s check failed: %v", name, err)
		return "failed"
	}
	return "ok"
}

func (h *Handler) checkDatabase(ctx context.Context) error {
	if h.db == nil {
		return errNotConfigured
	}
	sqlDB, err := h.db.DB()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return sqlDB.PingContext(ctx)
}

func (h *Handler) checkRedis(ctx context.Context) error {
	if h.redis == nil {
		return errNotConfigured
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return h.redis.Ping(ctx).Err()
}

// errNotConfigured is what a nil dependency reports. A replica missing one
// cannot serve, so this is a failure rather than something to skip.
var errNotConfigured = errors.New("dependency is not configured")
