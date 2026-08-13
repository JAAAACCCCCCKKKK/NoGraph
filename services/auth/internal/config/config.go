package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Config holds application configuration loaded from environment variables.
type Config struct {
	AppEnv             string
	DatabaseURL        string
	GitHubClientID     string
	GitHubClientSecret string
	Port               string

	// PublicBaseURL is the externally reachable origin of this service. The
	// GitHub OAuth callback URL is derived from it, so it must match the
	// "Authorization callback URL" registered on the GitHub OAuth app.
	PublicBaseURL string

	// TokenExpireSeconds is the API token lifetime, defaulting to 24 hours.
	TokenExpireSeconds int

	// SPARedirectURL is where the OAuth callback sends the browser, carrying a
	// single-use handoff code. Leave it empty to have the callback return the
	// token as JSON instead, which is what curl and Postman want.
	SPARedirectURL string

	// CORSAllowedOrigins is the exact-match allowlist for cross-origin
	// requests, e.g. "http://127.0.0.1:5173". Empty disables CORS entirely.
	CORSAllowedOrigins []string
}

// Load reads variables from a .env file (if present) and the process
// environment, validates that required values are set, and returns a Config.
func Load() (*Config, error) {
	// Loading .env is best-effort: real environments may inject vars directly.
	_ = godotenv.Load()

	// TOKEN_EXPIRE_SECONDS supersedes the old JWT_EXPIRE_SECONDS; the former
	// name is still honoured so existing .env files keep working.
	expireKey := "TOKEN_EXPIRE_SECONDS"
	if os.Getenv(expireKey) == "" && os.Getenv("JWT_EXPIRE_SECONDS") != "" {
		expireKey = "JWT_EXPIRE_SECONDS"
	}
	expireSeconds, err := getenvInt(expireKey, 24*60*60)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		AppEnv:             os.Getenv("APP_ENV"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		GitHubClientID:     os.Getenv("GITHUB_CLIENT_ID"),
		GitHubClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		Port:               getenvDefault("PORT", "8080"),
		// 127.0.0.1 rather than localhost, deliberately and consistently:
		// cookies are host-scoped, so mixing the two hosts silently drops the
		// state and session cookies mid-flow.
		PublicBaseURL:      strings.TrimRight(getenvDefault("PUBLIC_BASE_URL", "http://127.0.0.1:8080"), "/"),
		TokenExpireSeconds: expireSeconds,
		SPARedirectURL:     strings.TrimRight(os.Getenv("SPA_REDIRECT_URL"), "/"),
		CORSAllowedOrigins: splitList(os.Getenv("CORS_ALLOWED_ORIGINS")),
	}

	required := map[string]string{
		"APP_ENV":              cfg.AppEnv,
		"DATABASE_URL":         cfg.DatabaseURL,
		"GITHUB_CLIENT_ID":     cfg.GitHubClientID,
		"GITHUB_CLIENT_SECRET": cfg.GitHubClientSecret,
	}
	for name, val := range required {
		if val == "" {
			return nil, fmt.Errorf("missing required environment variable: %s", name)
		}
	}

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

// getenvInt reads a positive integer variable, falling back when unset. A
// malformed value is an error rather than a silent fallback, so a typo in the
// environment fails at startup instead of quietly changing behavior.
func getenvInt(key string, fallback int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %q is not an integer", key, raw)
	}
	if v <= 0 {
		return 0, fmt.Errorf("invalid %s: must be positive, got %d", key, v)
	}
	return v, nil
}
