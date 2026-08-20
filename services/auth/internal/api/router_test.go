package api

import (
	"net/http"
	"net/http/httptest"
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
