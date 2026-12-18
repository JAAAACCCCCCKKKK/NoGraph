package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/realip"
	"github.com/joho/godotenv"
)

// Config holds application configuration loaded from environment variables.
type Config struct {
	AppEnv             string
	DatabaseURL        string
	GitHubClientID     string
	GitHubClientSecret string

	// GoogleClientID and GoogleClientSecret are optional: Google is mounted at
	// /auth/google/{issue,callback} only when both are set, exactly as GitHub
	// always is. Neither provider is required by the other.
	GoogleClientID     string
	GoogleClientSecret string

	Port string

	// GRPCPort is where the internal gRPC surface (internal/rpc) listens. It
	// is unauthenticated and not rate limited, so it is for other NoGraph
	// services only and must not be published beyond the internal network.
	// Optional; defaults to 9090.
	GRPCPort string

	// MetricsPort is where Prometheus reads /metrics (see internal/metrics).
	// Optional: empty, the default, serves no metrics. Like GRPCPort it must
	// not be published, and it must differ from both other ports.
	MetricsPort string

	// PublicBaseURL is the externally reachable origin of this service. The
	// GitHub OAuth callback URL is derived from it, so it must match the
	// "Authorization callback URL" registered on the GitHub OAuth app.
	PublicBaseURL string

	// FirstSuperuserGitHubEmail bootstraps the first privileged account. When a
	// *new* account is created and the provider reports this address among its
	// verified ones, that account is granted the whole permission catalog and
	// the token being issued receives it too.
	//
	// It fires only on account creation, so it cannot re-privilege an account
	// that already exists, and it is the only path by which permissions are
	// granted outside the database. Setting it also adds the user:email OAuth
	// scope, since the address has to come from somewhere — unset it once the
	// first superuser exists, and the consent prompt narrows back to nothing.
	//
	// The address is compared in memory and never stored.
	FirstSuperuserGitHubEmail string

	// FirstSuperuserGoogleEmail is Google's counterpart to
	// FirstSuperuserGitHubEmail, and works identically: it fires only when a
	// *new* account is created through the Google flow and Google reports this
	// address among its verified ones. The two are independent — an account
	// created via GitHub is never bootstrapped by this one, and vice versa —
	// so a deployment offering both providers configures each address on its
	// own terms.
	FirstSuperuserGoogleEmail string

	// SPARedirectURL is where the OAuth callback sends the browser, carrying a
	// single-use handoff code. Leave it empty to have the callback return the
	// token as JSON instead, which is what curl and Postman want.
	SPARedirectURL string

	// CORSAllowedOrigins is the exact-match allowlist for cross-origin
	// requests, e.g. "http://127.0.0.1:5173". Empty disables CORS entirely.
	CORSAllowedOrigins []string

	// TrustedProxies are the reverse proxies whose X-Forwarded-For is
	// believed, from TRUSTED_PROXIES: IP addresses and CIDR prefixes,
	// separated by commas. Empty, the default, believes no forwarding header,
	// which is right when clients connect directly; behind a proxy, leaving it
	// empty rate limits every anonymous client as one. An entry that cannot be
	// read stops the service from starting. See internal/api/realip.
	TrustedProxies []netip.Prefix

	// RateLimitRPS is the sustained requests-per-second budget per rate-limit
	// key (IP or user). Optional; defaults to 5 if unset or unparsable.
	RateLimitRPS float64

	// RateLimitBurst is the number of requests a key may make instantaneously
	// before being throttled. Optional; defaults to 20 if unset or unparsable.
	RateLimitBurst int

	// VerifyRateLimitRPS and VerifyRateLimitBurst budget POST /auth/verify,
	// which deliberately gets its own bucket rather than sharing the one
	// above.
	//
	// Verify is unauthenticated by design, so its key is always the caller's
	// IP - and its caller is a downstream *service*, one IP fronting every
	// end user it serves. Metering that against a budget sized for one human
	// with a browser would throttle a service by how popular it is rather
	// than by anything a client did, and since downstream services fail
	// closed, every 429 would surface to a real user as a 503. The documented
	// integration is to verify once per inbound request, so the budget has to
	// be sized for that.
	//
	// These defaults are therefore high enough to be an abuse backstop rather
	// than a capacity limit: turn them down only if this service is exposed
	// to callers you do not run.
	VerifyRateLimitRPS   float64
	VerifyRateLimitBurst int

	// RedisURL points the rate limiter and the auth cache at a Redis
	// instance so their state is shared across replicas. A standard
	// redis:// or rediss:// URL, e.g. "redis://localhost:6379/0". Required:
	// this service has no in-process fallback for either.
	RedisURL string

	// AuthCacheTTL bounds how long RequireAuth trusts a cached token lookup
	// (see internal/api/authcache) before re-verifying it against the
	// database. Optional; defaults to 60 seconds if unset or unparsable.
	// Revocation does not wait on this - it is applied to the cache
	// immediately, regardless of TTL.
	AuthCacheTTL time.Duration

	// AMQPURL points at the RabbitMQ broker that token events are published
	// to (see internal/events), e.g. "amqp://user:pass@localhost:5672/".
	// Optional. Without it nothing is published and nothing is written to the
	// outbox; forum and chat then notice a suspended, revoked or deleted
	// token on their next periodic re-verify rather than at once.
	//
	// Only the URL's syntax is checked at startup. An unreachable broker does
	// not stop the service: events wait in the outbox until it returns.
	AMQPURL string
}

// Load reads variables from a .env file (if present) and the process
// environment, validates that required values are set, and returns a Config.
func Load() (*Config, error) {
	// Loading .env is best-effort: real environments may inject vars directly.
	_ = godotenv.Load()

	cfg := &Config{
		AppEnv:             os.Getenv("APP_ENV"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		GitHubClientID:     os.Getenv("GITHUB_CLIENT_ID"),
		GitHubClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		Port:               getenvDefault("PORT", "8080"),
		GRPCPort:           getenvDefault("GRPC_PORT", "9090"),
		MetricsPort:        strings.TrimSpace(os.Getenv("METRICS_PORT")),
		// 127.0.0.1 rather than localhost, deliberately and consistently:
		// cookies are host-scoped, so mixing the two hosts silently drops the
		// state and session cookies mid-flow.
		PublicBaseURL:             strings.TrimRight(getenvDefault("PUBLIC_BASE_URL", "http://127.0.0.1:8080"), "/"),
		FirstSuperuserGitHubEmail: strings.TrimSpace(os.Getenv("FIRST_SUPERUSER_GITHUB_EMAIL")),
		FirstSuperuserGoogleEmail: strings.TrimSpace(os.Getenv("FIRST_SUPERUSER_GOOGLE_EMAIL")),

		SPARedirectURL:     strings.TrimRight(os.Getenv("SPA_REDIRECT_URL"), "/"),
		CORSAllowedOrigins: splitList(os.Getenv("CORS_ALLOWED_ORIGINS")),

		RateLimitRPS:   getenvFloatDefault("RATE_LIMIT_RPS", 5),
		RateLimitBurst: getenvIntDefault("RATE_LIMIT_BURST", 20),

		VerifyRateLimitRPS:   getenvFloatDefault("VERIFY_RATE_LIMIT_RPS", 2000),
		VerifyRateLimitBurst: getenvIntDefault("VERIFY_RATE_LIMIT_BURST", 4000),

		RedisURL:     os.Getenv("REDIS_URL"),
		AuthCacheTTL: time.Duration(getenvIntDefault("AUTH_CACHE_TTL_SECONDS", 60)) * time.Second,

		AMQPURL: strings.TrimSpace(os.Getenv("AMQP_URL")),
	}

	required := map[string]string{
		"APP_ENV":              cfg.AppEnv,
		"DATABASE_URL":         cfg.DatabaseURL,
		"GITHUB_CLIENT_ID":     cfg.GitHubClientID,
		"GITHUB_CLIENT_SECRET": cfg.GitHubClientSecret,
		"REDIS_URL":            cfg.RedisURL,
	}
	for name, val := range required {
		if val == "" {
			return nil, fmt.Errorf("missing required environment variable: %s", name)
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
