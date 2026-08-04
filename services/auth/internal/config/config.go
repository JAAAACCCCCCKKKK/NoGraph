package config

import (
	"fmt"
	"os"

	"github.com/joho/godotenv"
)

// Config holds application configuration loaded from environment variables.
type Config struct {
	AppEnv             string
	DatabaseURL        string
	JWTSecret          string
	GitHubClientID     string
	GitHubClientSecret string
	Port               string
}

// Load reads variables from a .env file (if present) and the process
// environment, validates that required values are set, and returns a Config.
func Load() (*Config, error) {
	// Loading .env is best-effort: real environments may inject vars directly.
	_ = godotenv.Load()

	cfg := &Config{
		AppEnv:             os.Getenv("APP_ENV"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		JWTSecret:          os.Getenv("JWT_SECRET"),
		GitHubClientID:     os.Getenv("GITHUB_CLIENT_ID"),
		GitHubClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		Port:               getenvDefault("PORT", "8080"),
	}

	required := map[string]string{
		"APP_ENV":              cfg.AppEnv,
		"DATABASE_URL":         cfg.DatabaseURL,
		"JWT_SECRET":           cfg.JWTSecret,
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
