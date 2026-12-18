// Package config loads the service's configuration from the environment.
package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/realip"
	"github.com/joho/godotenv"
)

// Config holds application configuration loaded from environment variables.
type Config struct {
	AppEnv      string
	DatabaseURL string

	// RedisURL backs rate limiting and the WebSocket fan-out, both of which
	// must be shared across replicas. Required: neither has an in-process
	// fallback.
	RedisURL string

	// Port is the public HTTP and WebSocket listener.
	Port string

	// GRPCPort is the internal gRPC listener (ChatService). It is for other
	// NoGraph services only and must not be published beyond the internal
	// network.
	GRPCPort string

	// MetricsPort is where Prometheus reads /metrics (see internal/metrics).
	// Optional: empty, the default, serves no metrics. Like GRPCPort it must
	// not be published, and it must differ from both other ports.
	MetricsPort string

	// AuthGRPCAddr is the auth service's gRPC address, host:port. Required:
	// every authenticated request is verified against it.
	AuthGRPCAddr string

	// ForumGRPCAddr is the forum service's gRPC address. Optional: without it
	// rooms cannot be attached to a forum thread and member lists carry no
	// display names, and everything else works.
	ForumGRPCAddr string

	// InternalGRPCSecret is the shared secret this service requires on its
	// own gRPC surface and presents to the forum service. Optional, but set it
	// anywhere the gRPC ports are reachable by more than the NoGraph services.
	InternalGRPCSecret string

	// CORSAllowedOrigins is the exact-match allowlist for cross-origin
	// requests, and the list of origins allowed to open a WebSocket. Empty
	// disables CORS and limits sockets to same-origin and non-browser clients.
	CORSAllowedOrigins []string

	// TrustedProxies are the reverse proxies whose X-Forwarded-For is
	// believed, from TRUSTED_PROXIES: IP addresses and CIDR prefixes,
	// separated by commas. Empty, the default, believes no forwarding header,
	// which is right when clients connect directly; behind a proxy, leaving it
	// empty rate limits every anonymous client as one. An entry that cannot be
	// read stops the service from starting. See internal/api/realip.
	TrustedProxies []netip.Prefix

	// RateLimitRPS and RateLimitBurst budget each rate-limit key: the actor
	// when authenticated, the IP otherwise.
	RateLimitRPS   float64
	RateLimitBurst int

	// VerifyTimeout bounds one attempt at verifying a token against auth, and
	// VerifyRetries is how many more attempts follow a failure to get an
	// answer. A definitive answer is never retried.
	VerifyTimeout time.Duration
	VerifyRetries int

	// WSReverifyInterval is how often an open socket's token is checked
	// again, which bounds how long a revoked token keeps its connection.
	WSReverifyInterval time.Duration

	// AMQPURL points at the RabbitMQ broker auth publishes token events to
	// (see internal/events), e.g. "amqp://user:pass@localhost:5672/".
	// Optional. With it, a suspended, revoked or deleted token loses its
	// open sockets at once; without it they last until the next re-verify,
	// WSReverifyInterval at most. Either way that re-verify still runs.
	//
	// Only the URL's syntax is checked at startup. An unreachable broker does
	// not stop the service: the listener keeps trying to reconnect.
	AMQPURL string
}

// Load reads variables from a .env file (if present) and the process
// environment, validates that required values are set, and returns a Config.
func Load() (*Config, error) {
	// Loading .env is best-effort: real environments may inject vars directly.
	_ = godotenv.Load()

	cfg := &Config{
		AppEnv:        os.Getenv("APP_ENV"),
		DatabaseURL:   os.Getenv("DATABASE_URL"),
		RedisURL:      os.Getenv("REDIS_URL"),
		Port:          getenvDefault("PORT", "8082"),
		GRPCPort:      getenvDefault("GRPC_PORT", "9092"),
		MetricsPort:   strings.TrimSpace(os.Getenv("METRICS_PORT")),
		AuthGRPCAddr:  os.Getenv("AUTH_GRPC_ADDR"),
		ForumGRPCAddr: os.Getenv("FORUM_GRPC_ADDR"),

		InternalGRPCSecret: os.Getenv("INTERNAL_GRPC_SECRET"),
		CORSAllowedOrigins: splitList(os.Getenv("CORS_ALLOWED_ORIGINS")),

		RateLimitRPS:   getenvFloatDefault("RATE_LIMIT_RPS", 10),
		RateLimitBurst: getenvIntDefault("RATE_LIMIT_BURST", 40),

		VerifyTimeout: time.Duration(getenvIntDefault("AUTH_VERIFY_TIMEOUT_MS", 500)) * time.Millisecond,
		VerifyRetries: getenvIntDefault("AUTH_VERIFY_RETRIES", 1),

		WSReverifyInterval: time.Duration(getenvIntDefault("WS_REVERIFY_SECONDS", 30)) * time.Second,

		AMQPURL: strings.TrimSpace(os.Getenv("AMQP_URL")),
	}

	required := []struct{ name, val string }{
		{"APP_ENV", cfg.AppEnv},
		{"DATABASE_URL", cfg.DatabaseURL},
		{"REDIS_URL", cfg.RedisURL},
		{"AUTH_GRPC_ADDR", cfg.AuthGRPCAddr},
	}
	for _, v := range required {
		if v.val == "" {
			return nil, fmt.Errorf("missing required environment variable: %s", v.name)
		}
	}

	trusted, err := realip.ParseTrusted(os.Getenv("TRUSTED_PROXIES"))
	if err != nil {
		return nil, fmt.Errorf("TRUSTED_PROXIES: %w", err)
	}
	cfg.TrustedProxies = trusted

	return cfg, nil
}

// splitList parses a comma-separated variable, dropping empty entries so a
// trailing comma cannot introduce an empty origin that matches nothing useful.
func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func getenvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getenvIntDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func getenvFloatDefault(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}
