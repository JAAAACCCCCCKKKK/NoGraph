package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const spaOrigin = "http://127.0.0.1:5173"

// testRedis spins up an in-memory Redis stand-in for tests, since the router
// mounts a global rate limiter that requires a live Redis client.
func testRedis(t *testing.T) redis.Cmdable {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func testServer(t *testing.T) *Server {
	return &Server{
		Cfg: &config.Config{
			AppEnv:             "test",
			GitHubClientID:     "test-client-id",
			GitHubClientSecret: "test-client-secret",
			PublicBaseURL:      "http://127.0.0.1:8080",
		},
		Redis: testRedis(t),
	}
}

func corsServer(t *testing.T) *Server {
	s := testServer(t)
	s.Cfg.CORSAllowedOrigins = []string{spaOrigin}
	return s
}

func TestCORSAllowsConfiguredOrigin(t *testing.T) {
	handler := NewRouter(corsServer(t))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", spaOrigin)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != spaOrigin {
		t.Errorf("expected the origin echoed back, got %q", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("expected Vary to include Origin, got %q", got)
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Error("expected Authorization to be an allowed header")
	}
}

// TestCORSNeverAllowsCredentials pins the decision that the SPA authenticates
// with a header, not a cookie. Turning credentials on would let a hostile page
// ride a logged-in user's cookies.
func TestCORSNeverAllowsCredentials(t *testing.T) {
	handler := NewRouter(corsServer(t))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", spaOrigin)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("expected no credentials header, got %q", got)
	}
}

func TestCORSRejectsUnknownOrigins(t *testing.T) {
	handler := NewRouter(corsServer(t))

	// Origins that a prefix or suffix match would wrongly admit.
	hostile := []string{
		"http://evil.com",
		"http://127.0.0.1:5173.evil.com",
		"http://127.0.0.1:5174",
		"https://127.0.0.1:5173",
		spaOrigin + ".evil.com",
	}

	for _, origin := range hostile {
		t.Run(origin, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("origin %q was allowed (got %q)", origin, got)
			}
		})
	}
}

func TestCORSPreflightShortCircuits(t *testing.T) {
	handler := NewRouter(corsServer(t))

	req := httptest.NewRequest(http.MethodOptions, "/auth/exchange", nil)
	req.Header.Set("Origin", spaOrigin)
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for preflight, got %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Errorf("expected POST among allowed methods, got %q", got)
	}
}

// TestCORSDisabledByDefault: with no configured origins, no CORS headers are
// emitted at all.
func TestCORSDisabledByDefault(t *testing.T) {
	handler := NewRouter(&Server{
		Cfg:   &config.Config{PublicBaseURL: "http://127.0.0.1:8080"},
		Redis: testRedis(t),
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", spaOrigin)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("expected no CORS headers when unconfigured, got %q", got)
	}
}
