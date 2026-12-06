package api

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn/authntest"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const spaOrigin = "http://127.0.0.1:5173"

// testServer is a router with no database behind it, which is all that the
// cross-cutting middleware needs: these tests are about what happens before a
// handler runs.
func testServer(t *testing.T, cfg *config.Config) http.Handler {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	if cfg.RateLimitRPS == 0 {
		cfg.RateLimitRPS, cfg.RateLimitBurst = 1000, 1000
	}
	handler, _ := NewRouter(&Server{
		Cfg: cfg, Redis: rdb, Verifier: authntest.New(),
		Hub: realtime.NewHub(rdb, "test:router"),
	})
	return handler
}

func request(handler http.Handler, method, path, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestCORSAllowsConfiguredOrigin(t *testing.T) {
	handler := testServer(t, &config.Config{CORSAllowedOrigins: []string{spaOrigin}})
	rec := request(handler, http.MethodGet, "/", spaOrigin)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != spaOrigin {
		t.Errorf("Allow-Origin = %q, want the origin echoed back", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want it to include Origin so caches keep origins apart", got)
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Error("Authorization is not an allowed header; a browser could never send a token")
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		if !strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), method) {
			t.Errorf("%s is not an allowed method; a browser could never edit or delete a message", method)
		}
	}
	// Tokens travel in a header, so credentials mode is never needed, and
	// leaving it off means a hostile page cannot ride anyone's cookies.
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Allow-Credentials = %q, want it absent", got)
	}
}

// Matching is exact. Prefix and suffix rules are how CORS allowlists get
// bypassed: "evil-example.com" suffix-matches "example.com".
func TestCORSRefusesEverythingElse(t *testing.T) {
	handler := testServer(t, &config.Config{CORSAllowedOrigins: []string{spaOrigin}})

	for _, origin := range []string{
		"http://evil.example",
		spaOrigin + ".evil.example",
		"http://evil-127.0.0.1:5173",
		strings.Replace(spaOrigin, "http://", "https://", 1),
	} {
		rec := request(handler, http.MethodGet, "/", origin)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("origin %q was allowed (Allow-Origin = %q)", origin, got)
		}
	}
}

func TestCORSIsOffWhenUnconfigured(t *testing.T) {
	handler := testServer(t, &config.Config{})
	rec := request(handler, http.MethodGet, "/", spaOrigin)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Allow-Origin = %q with no allowlist configured", got)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d; a same-origin request must still be served", rec.Code)
	}
}

// A preflight ends at the middleware whether or not the origin is allowed:
// it must never reach a handler, and a refused one simply gets no headers.
func TestPreflightEndsAtTheMiddleware(t *testing.T) {
	handler := testServer(t, &config.Config{CORSAllowedOrigins: []string{spaOrigin}})

	allowed := request(handler, http.MethodOptions, "/rooms", spaOrigin)
	if allowed.Code != http.StatusNoContent || allowed.Header().Get("Access-Control-Allow-Origin") != spaOrigin {
		t.Errorf("allowed preflight = %d with Allow-Origin %q", allowed.Code, allowed.Header().Get("Access-Control-Allow-Origin"))
	}

	refused := request(handler, http.MethodOptions, "/rooms", "http://evil.example")
	if refused.Code != http.StatusNoContent || refused.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("refused preflight = %d with Allow-Origin %q", refused.Code, refused.Header().Get("Access-Control-Allow-Origin"))
	}
}

// The probes are exempt from the rate limiter, because a throttled probe is
// indistinguishable from a dead replica. Everything else is not.
func TestProbesAreExemptFromTheRateLimit(t *testing.T) {
	handler := testServer(t, &config.Config{RateLimitRPS: 0.0001, RateLimitBurst: 1})

	if code := request(handler, http.MethodGet, "/", "").Code; code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
	limited := request(handler, http.MethodGet, "/", "")
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429 once the budget is spent", limited.Code)
	}
	if limited.Header().Get("Retry-After") == "" {
		t.Error("a 429 must say when to retry")
	}

	for range 5 {
		if code := request(handler, http.MethodGet, "/healthz", "").Code; code != http.StatusOK {
			t.Fatalf("/healthz = %d while the caller is rate limited, want 200", code)
		}
	}
	// 503 because no database is wired - the point is that it is not a 429.
	if code := request(handler, http.MethodGet, "/readyz", "").Code; code == http.StatusTooManyRequests {
		t.Error("/readyz was rate limited")
	}
}

// One list configures both CORS and the WebSocket origin check, so an origin
// allowed to call the API is exactly an origin allowed to open a socket.
func TestOriginHosts(t *testing.T) {
	got := originHosts([]string{"https://app.example.com", "http://127.0.0.1:5173", "not a url", "", "no-scheme.example"})
	want := []string{"app.example.com", "127.0.0.1:5173"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("originHosts = %q, want %q", got, want)
	}
}

// An anonymous client is rate limited by its address, and naming another
// address in a header of its own does not buy it a fresh budget. Behind a
// trusted proxy the address the proxy reports is the one limited, so two
// clients behind the same proxy are not limited as one.
func TestAForgedForwardingHeaderDoesNotEscapeTheRateLimit(t *testing.T) {
	get := func(handler http.Handler, remote, claimed string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", claimed)
		req.Header.Set("X-Real-IP", claimed)
		req.Header.Set("True-Client-IP", claimed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	direct := testServer(t, &config.Config{RateLimitRPS: 0.0001, RateLimitBurst: 1})
	if code := get(direct, "198.51.100.9:4000", "203.0.113.1"); code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
	if code := get(direct, "198.51.100.9:4000", "203.0.113.2"); code != http.StatusTooManyRequests {
		t.Errorf("a client claiming another address = %d, want 429: the claim must not count", code)
	}

	proxied := testServer(t, &config.Config{
		RateLimitRPS: 0.0001, RateLimitBurst: 1,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")},
	})
	if code := get(proxied, "10.42.0.7:5000", "203.0.113.1"); code != http.StatusOK {
		t.Fatalf("first client behind the proxy = %d, want 200", code)
	}
	if code := get(proxied, "10.42.0.7:5000", "203.0.113.2"); code != http.StatusOK {
		t.Errorf("second client behind the proxy = %d, want 200 from a budget of its own", code)
	}
	if code := get(proxied, "10.42.0.7:5000", "203.0.113.1"); code != http.StatusTooManyRequests {
		t.Errorf("first client again = %d, want 429", code)
	}
}
