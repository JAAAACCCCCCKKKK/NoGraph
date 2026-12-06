package api

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// TestRouterMountsEveryPackage is the integration point the split created a
// need for: each feature package now tests its own routes in isolation, so
// nothing else would catch two packages colliding on the real router.
//
// Health mounts a sub-router at "/", which registers a catch-all. This asserts
// it does not swallow sibling prefixes, and that the auth routes it sits beside
// stay reachable.
func TestRouterMountsEveryPackage(t *testing.T) {
	handler := NewRouter(testServer(t))

	cases := []struct {
		name   string
		method string
		path   string
		// browser marks a route that only serves a top-level navigation.
		browser bool
		want    int
	}{
		{"health", http.MethodGet, "/", false, http.StatusOK},
		{"public auth route", http.MethodGet, "/auth/github/issue", true, http.StatusTemporaryRedirect},
		{"protected auth route", http.MethodGet, "/auth/me", false, http.StatusUnauthorized},
		{"protected token route", http.MethodGet, "/auth/tokens", false, http.StatusUnauthorized},
		{"verify", http.MethodPost, "/auth/verify", false, http.StatusBadRequest},
		{"unknown path", http.MethodGet, "/nope", false, http.StatusNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.browser {
				req.Header.Set("Sec-Fetch-Dest", "document")
				req.Header.Set("Sec-Fetch-Mode", "navigate")
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Fatalf("%s %s: expected %d, got %d", tc.method, tc.path, tc.want, rec.Code)
			}
		})
	}
}

// TestProbesAreNotRateLimited pins the one exemption in NewRouter. A probe
// that gets a 429 looks exactly like a dead replica, so an orchestrator would
// restart or drain a process that was merely busy — the rate limiter would
// turn a traffic spike into an outage.
func TestProbesAreNotRateLimited(t *testing.T) {
	s := testServer(t)
	// A budget of one request, so anything metered is refused immediately.
	s.Cfg.RateLimitRPS = 0.0001
	s.Cfg.RateLimitBurst = 1
	handler := NewRouter(s)

	// Spend the budget on a metered route, and confirm it really is spent.
	drain := func() int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		return rec.Code
	}
	if code := drain(); code != http.StatusOK {
		t.Fatalf("first metered request: expected 200, got %d", code)
	}
	if code := drain(); code != http.StatusTooManyRequests {
		t.Fatalf("second metered request: expected the budget to be exhausted (429), got %d", code)
	}

	for _, path := range []string{"/healthz", "/readyz"} {
		for i := range 3 {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code == http.StatusTooManyRequests {
				t.Errorf("%s was rate limited on request %d", path, i+1)
			}
		}
	}
}

// TestVerifyHasItsOwnBudget pins the second exemption NewRouter makes, and the
// reason it exists.
//
// /auth/verify is unauthenticated by design, so it always keys on IP — and its
// caller is a downstream service, one address fronting every end user it
// serves, told by docs/API.md to call here once per inbound request. Sharing
// the user-facing bucket would throttle such a service by how popular it is
// rather than by anything any caller did, and because downstream services fail
// closed, each 429 would reach a real person as a 503.
//
// So the shared budget being spent to nothing must leave verify answering, and
// verify's traffic must not spend the shared budget either — a service
// resolving tokens cannot be allowed to evict the user-facing routes on its
// own address.
func TestVerifyHasItsOwnBudget(t *testing.T) {
	s := testServer(t)
	// A shared budget of one request, so anything drawing on it is refused
	// immediately. Verify's own budget is left at its (high) default.
	s.Cfg.RateLimitRPS = 0.0001
	s.Cfg.RateLimitBurst = 1
	s.Cfg.VerifyRateLimitRPS = 2000
	s.Cfg.VerifyRateLimitBurst = 4000
	handler := NewRouter(s)

	post := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	get := func(path string) int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	// Verify runs well past the shared burst of 1. A malformed hash is enough:
	// it is answered 400 before any lookup, so this needs no database, and a
	// 429 would displace that 400 visibly.
	const malformed = `{"hash":"not-a-hash"}`
	for i := range 25 {
		if code := post("/auth/verify", malformed); code != http.StatusBadRequest {
			t.Fatalf("verify %d: expected 400, got %d — verify is drawing on the shared budget", i, code)
		}
	}

	// And none of that spent the user-facing budget, which is still whole.
	if code := get("/"); code != http.StatusOK {
		t.Fatalf("first user-facing request: expected 200, got %d — verify ate the shared budget", code)
	}
	if code := get("/"); code != http.StatusTooManyRequests {
		t.Fatalf("expected the shared budget to be spent after one request, got %d", code)
	}

	// The shared budget being exhausted must not reach verify at all: this is
	// the case where a busy user-facing route would otherwise take a whole
	// platform's authentication down with it.
	if code := post("/auth/verify", malformed); code != http.StatusBadRequest {
		t.Errorf("verify answered %d once the shared budget was spent; it must have its own", code)
	}
}

// TestVerifyIsStillRateLimited: its own budget, not no budget. The endpoint is
// unauthenticated and public, so something has to remain as an abuse backstop
// — the change is that the ceiling is sized for service-to-service traffic
// rather than for one human with a browser.
func TestVerifyIsStillRateLimited(t *testing.T) {
	s := testServer(t)
	s.Cfg.VerifyRateLimitRPS = 0.0001
	s.Cfg.VerifyRateLimitBurst = 1
	handler := NewRouter(s)

	verify := func() int {
		req := httptest.NewRequest(http.MethodPost, "/auth/verify", strings.NewReader(`{"hash":"not-a-hash"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := verify(); code != http.StatusBadRequest {
		t.Fatalf("first verify: expected 400, got %d", code)
	}
	if code := verify(); code != http.StatusTooManyRequests {
		t.Errorf("expected verify's own budget to be enforced (429), got %d", code)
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

	direct := func() http.Handler {
		s := testServer(t)
		s.Cfg.RateLimitRPS, s.Cfg.RateLimitBurst = 0.0001, 1
		return NewRouter(s)
	}()
	if code := get(direct, "198.51.100.9:4000", "203.0.113.1"); code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
	if code := get(direct, "198.51.100.9:4000", "203.0.113.2"); code != http.StatusTooManyRequests {
		t.Errorf("a client claiming another address = %d, want 429: the claim must not count", code)
	}

	proxied := func() http.Handler {
		s := testServer(t)
		s.Cfg.RateLimitRPS, s.Cfg.RateLimitBurst = 0.0001, 1
		s.Cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}
		return NewRouter(s)
	}()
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
