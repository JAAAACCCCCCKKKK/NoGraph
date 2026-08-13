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
		PublicBaseURL:      strings.TrimRight(getenvDefault("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		TokenExpireSeconds: expireSeconds,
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
