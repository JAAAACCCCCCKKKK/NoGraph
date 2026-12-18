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
	"APP_ENV":        "test",
	"DATABASE_URL":   "postgres://localhost/nograph_chat",
	"REDIS_URL":      "redis://localhost:6379/0",
	"AUTH_GRPC_ADDR": "localhost:9090",
}

// optional lists every variable Load reads beyond the required ones. Tests
// clear them all first, so a variable set in the developer's shell or .env
// cannot change what a test sees.
var optional = []string{
	"PORT", "GRPC_PORT", "FORUM_GRPC_ADDR", "INTERNAL_GRPC_SECRET", "CORS_ALLOWED_ORIGINS",
	"RATE_LIMIT_RPS", "RATE_LIMIT_BURST", "AUTH_VERIFY_TIMEOUT_MS", "AUTH_VERIFY_RETRIES",
	"WS_REVERIFY_SECONDS", "AMQP_URL", "TRUSTED_PROXIES", "METRICS_PORT",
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

	if cfg.Port != "8082" || cfg.GRPCPort != "9092" {
		t.Errorf("ports = %s / %s, want 8082 / 9092", cfg.Port, cfg.GRPCPort)
	}
	if cfg.RateLimitRPS != 10 || cfg.RateLimitBurst != 40 {
		t.Errorf("rate limit = %v / %d, want 10 / 40", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
	if cfg.VerifyTimeout != 500*time.Millisecond || cfg.VerifyRetries != 1 {
		t.Errorf("verify = %v / %d, want 500ms / 1", cfg.VerifyTimeout, cfg.VerifyRetries)
	}
	if cfg.WSReverifyInterval != 30*time.Second {
		t.Errorf("reverify interval = %v, want 30s", cfg.WSReverifyInterval)
	}
	// Optional peers and secrets are off, not defaulted to something.
	if cfg.ForumGRPCAddr != "" || cfg.InternalGRPCSecret != "" || cfg.CORSAllowedOrigins != nil || cfg.TrustedProxies != nil ||
		cfg.AMQPURL != "" || cfg.MetricsPort != "" {
		t.Errorf("optional settings were not empty: %+v", cfg)
	}
}

func TestLoadReadsEveryVariable(t *testing.T) {
	setRequired(t)
	for key, value := range map[string]string{
		"PORT":                   "18081",
		"GRPC_PORT":              "19091",
		"FORUM_GRPC_ADDR":        "forum:9090",
		"INTERNAL_GRPC_SECRET":   "s3cret",
		"CORS_ALLOWED_ORIGINS":   " http://a.example , ,http://b.example,",
		"RATE_LIMIT_RPS":         "2.5",
		"RATE_LIMIT_BURST":       "7",
		"AUTH_VERIFY_TIMEOUT_MS": "250",
		"AUTH_VERIFY_RETRIES":    "3",
		"WS_REVERIFY_SECONDS":    "5",
		"AMQP_URL":               " amqp://user:pass@broker:5672/ ",
		"TRUSTED_PROXIES":        " 10.42.0.0/16, ,192.0.2.7 ",
		"METRICS_PORT":           " 19191 ",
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
		RedisURL:           required["REDIS_URL"],
		Port:               "18081",
		GRPCPort:           "19091",
		AuthGRPCAddr:       "localhost:9090",
		ForumGRPCAddr:      "forum:9090",
		InternalGRPCSecret: "s3cret",
		// Trimmed, and the empty entries a stray comma leaves are dropped.
		CORSAllowedOrigins: []string{"http://a.example", "http://b.example"},
		RateLimitRPS:       2.5,
		RateLimitBurst:     7,
		VerifyTimeout:      250 * time.Millisecond,
		VerifyRetries:      3,
		WSReverifyInterval: 5 * time.Second,
		AMQPURL:            "amqp://user:pass@broker:5672/",
		// One address is a prefix of its own.
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16"), netip.MustParsePrefix("192.0.2.7/32")},
		MetricsPort:    "19191",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config =\n %+v\nwant\n %+v", cfg, want)
	}
}

// A typo in a number must not take the service down: the default applies.
func TestLoadFallsBackOnUnparsableNumbers(t *testing.T) {
	setRequired(t)
	t.Setenv("RATE_LIMIT_RPS", "fast")
	t.Setenv("RATE_LIMIT_BURST", "lots")
	t.Setenv("WS_REVERIFY_SECONDS", "30s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimitRPS != 10 || cfg.RateLimitBurst != 40 || cfg.WSReverifyInterval != 30*time.Second {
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
