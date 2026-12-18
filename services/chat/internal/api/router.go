// Package api assembles the HTTP surface. It owns the root router and the
// cross-cutting middleware, and delegates every endpoint to a feature package
// under internal/api/.
package api

import (
	"net/http"
	"net/url"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/chat"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/realip"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/metrics"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Server wires together dependencies shared across HTTP handlers.
type Server struct {
	DB  *gorm.DB
	Cfg *config.Config
	// Redis backs rate limiting and presence. Must be non-nil: there is no
	// in-process fallback.
	Redis redis.Cmdable
	// Hub fans events out to sockets. NewRouter installs a tap on it, so it
	// must not have been started yet; start it once NewRouter has returned.
	Hub *realtime.Hub
	// Verifier resolves tokens against the auth service.
	Verifier authn.Verifier
	// Forum is the forum service client. Nil disables thread-attached rooms
	// and display names.
	Forum forumv1.ForumServiceClient
}

// NewRouter builds the application router and mounts every feature package.
// It returns the chat handler as well, because the gRPC server shares its
// presence tracker.
func NewRouter(s *Server) (http.Handler, *chat.Handler) {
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

	healthz := health.New(s.DB, s.Redis)
	chatH := chat.New(s.DB, s.Redis, s.Hub, s.Verifier, s.Forum, chat.Options{
		OriginPatterns: originHosts(s.Cfg.CORSAllowedOrigins),
		ReverifyEvery:  s.Cfg.WSReverifyInterval,
	})

	// Probes sit outside the rate limiter: a throttled probe is
	// indistinguishable from a dead replica.
	healthz.Probes(r)

	r.Group(func(r chi.Router) {
		// Per IP. Authenticated routes add a per-actor budget of their own on
		// top; see chat.Routes.
		r.Use(ratelimit.Limit(ratelimit.Config{
			RequestsPerSecond: s.Cfg.RateLimitRPS,
			Burst:             s.Cfg.RateLimitBurst,
			Redis:             s.Redis,
		}))

		healthz.Routes(r)
		chatH.Routes(r)
	})

	return r, chatH
}

// originHosts turns the CORS allowlist, which holds full origins such as
// "https://app.example.com", into the host patterns the WebSocket handshake
// checks an Origin header against. One list configures both, so an origin
// allowed to call the API is exactly an origin allowed to open a socket.
func originHosts(origins []string) []string {
	hosts := make([]string, 0, len(origins))
	for _, origin := range origins {
		if u, err := url.Parse(origin); err == nil && u.Host != "" {
			hosts = append(hosts, u.Host)
		}
	}
	return hosts
}
