package config

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

// required is the smallest environment Load accepts.
var required = map[string]string{
	"APP_ENV":              "test",
	"DATABASE_URL":         "postgres://localhost/nograph_auth",
	"GITHUB_CLIENT_ID":     "client-id",
	"GITHUB_CLIENT_SECRET": "client-secret",
	"REDIS_URL":            "redis://localhost:6379/0",
}

// optional lists every variable Load reads beyond the required ones. Tests
// clear them all first, so a variable set in the developer's shell cannot
// change what a test sees.
var optional = []string{
	"GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET", "PORT", "GRPC_PORT", "PUBLIC_BASE_URL",
	"FIRST_SUPERUSER_GITHUB_EMAIL", "FIRST_SUPERUSER_GOOGLE_EMAIL", "SPA_REDIRECT_URL",
	"CORS_ALLOWED_ORIGINS", "RATE_LIMIT_RPS", "RATE_LIMIT_BURST",
	"VERIFY_RATE_LIMIT_RPS", "VERIFY_RATE_LIMIT_BURST", "AUTH_CACHE_TTL_SECONDS",
	"AMQP_URL", "TRUSTED_PROXIES", "METRICS_PORT",
}

func setRequired(t *testing.T) {
	t.Helper()
	for key, value := range required {
		t.Setenv(key, value)
	}
	for _, key := range optional {
		t.Setenv(key, "")
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	setRequired(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Port != "8080" || cfg.GRPCPort != "9090" {
		t.Errorf("ports = %s / %s, want 8080 / 9090", cfg.Port, cfg.GRPCPort)
	}
	// 127.0.0.1, not localhost: cookies are host-scoped, and the default has
	// to match the host the documentation tells people to use.
	if cfg.PublicBaseURL != "http://127.0.0.1:8080" {
		t.Errorf("PublicBaseURL = %q", cfg.PublicBaseURL)
	}
	if cfg.RateLimitRPS != 5 || cfg.RateLimitBurst != 20 {
		t.Errorf("rate limit = %v / %d, want 5 / 20", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
	// Verify's budget is a separate, much larger one: its caller is a whole
	// downstream service, not one person.
	if cfg.VerifyRateLimitRPS != 2000 || cfg.VerifyRateLimitBurst != 4000 {
		t.Errorf("verify rate limit = %v / %d, want 2000 / 4000", cfg.VerifyRateLimitRPS, cfg.VerifyRateLimitBurst)
	}
	if cfg.AuthCacheTTL != 60*time.Second {
		t.Errorf("AuthCacheTTL = %v, want 60s", cfg.AuthCacheTTL)
	}
	// Google is off, the bootstrap is off, CORS is off, and the callback
	// returns JSON - none of them defaulted to something.
	if cfg.GoogleClientID != "" || cfg.FirstSuperuserGitHubEmail != "" || cfg.FirstSuperuserGoogleEmail != "" ||
		cfg.SPARedirectURL != "" || cfg.CORSAllowedOrigins != nil || cfg.TrustedProxies != nil || cfg.AMQPURL != "" ||
		cfg.MetricsPort != "" {
		t.Errorf("optional settings were not empty: %+v", cfg)
	}
}

func TestLoadReadsEveryVariable(t *testing.T) {
	setRequired(t)
	for key, value := range map[string]string{
		"GOOGLE_CLIENT_ID":             "g-id",
		"GOOGLE_CLIENT_SECRET":         "g-secret",
		"PORT":                         "18080",
		"GRPC_PORT":                    "19090",
		"PUBLIC_BASE_URL":              "https://auth.example.com/",
		"FIRST_SUPERUSER_GITHUB_EMAIL": "  founder@example.com ",
		"FIRST_SUPERUSER_GOOGLE_EMAIL": "founder@gmail.example",
		"SPA_REDIRECT_URL":             "https://app.example.com/",
		"CORS_ALLOWED_ORIGINS":         " https://a.example , ,https://b.example,",
		"RATE_LIMIT_RPS":               "2.5",
		"RATE_LIMIT_BURST":             "7",
		"VERIFY_RATE_LIMIT_RPS":        "150",
		"VERIFY_RATE_LIMIT_BURST":      "300",
		"AUTH_CACHE_TTL_SECONDS":       "15",
		"AMQP_URL":                     " amqp://user:pass@broker:5672/ ",
		"TRUSTED_PROXIES":              " 10.42.0.0/16, ,192.0.2.7 ",
		"METRICS_PORT":                 " 19191 ",
	} {
		t.Setenv(key, value)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	want := &Config{
		AppEnv:             "test",
		DatabaseURL:        required["DATABASE_URL"],
		GitHubClientID:     "client-id",
		GitHubClientSecret: "client-secret",
		GoogleClientID:     "g-id",
		GoogleClientSecret: "g-secret",
		Port:               "18080",
		GRPCPort:           "19090",
		MetricsPort:        "19191",
		// A trailing slash would double up when a path is appended, and the
		// OAuth callback URL has to match the registered one exactly.
		PublicBaseURL:             "https://auth.example.com",
		FirstSuperuserGitHubEmail: "founder@example.com",
		FirstSuperuserGoogleEmail: "founder@gmail.example",
		SPARedirectURL:            "https://app.example.com",
		// Trimmed, and the empty entries a stray comma leaves are dropped.
		CORSAllowedOrigins:   []string{"https://a.example", "https://b.example"},
		RateLimitRPS:         2.5,
		RateLimitBurst:       7,
		VerifyRateLimitRPS:   150,
		VerifyRateLimitBurst: 300,
		RedisURL:             required["REDIS_URL"],
		AuthCacheTTL:         15 * time.Second,
		AMQPURL:              "amqp://user:pass@broker:5672/",
		// One address is a prefix of its own.
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16"), netip.MustParsePrefix("192.0.2.7/32")},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config =\n %+v\nwant\n %+v", cfg, want)
	}
}

// Optional variables fall back to their default when unparsable, as the
// README promises: a typo in a number must not take the service down.
func TestLoadFallsBackOnUnparsableNumbers(t *testing.T) {
	setRequired(t)
	t.Setenv("RATE_LIMIT_RPS", "fast")
	t.Setenv("RATE_LIMIT_BURST", "lots")
	t.Setenv("AUTH_CACHE_TTL_SECONDS", "60s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimitRPS != 5 || cfg.RateLimitBurst != 20 || cfg.AuthCacheTTL != 60*time.Second {
		t.Errorf("unparsable values did not fall back to defaults: %+v", cfg)
	}
}

// Each required variable, when missing, is named in the error - so an
// operator reads what to fix rather than guessing.
func TestLoadNamesTheMissingVariable(t *testing.T) {
	for name := range required {
		t.Run(name, func(t *testing.T) {
			setRequired(t)
			t.Setenv(name, "")

			_, err := Load()
			if err == nil {
				t.Fatalf("Load succeeded without %s", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error %q does not name %s", err, name)
			}
		})
	}
}

// Unlike a number, a trusted proxy that cannot be read is not defaulted: no
// default is right. Trusting nothing behind a proxy rate limits everyone as
// one client, and guessing could trust a client to choose its own address.
func TestLoadRefusesAnUnreadableTrustedProxy(t *testing.T) {
	setRequired(t)
	t.Setenv("TRUSTED_PROXIES", "10.42.0.0/16, traefik")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") || !strings.Contains(err.Error(), "traefik") {
		t.Errorf("Load = %v, want an error naming TRUSTED_PROXIES and the entry", err)
	}
}
