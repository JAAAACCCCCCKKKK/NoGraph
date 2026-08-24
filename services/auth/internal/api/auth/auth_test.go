package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authcache"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
)

// testRedis spins up an in-memory Redis stand-in for tests, since Routes
// mounts a rate limiter that requires a live Redis client.
func testRedis(t *testing.T) redis.Cmdable {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func testHandler(t *testing.T) *Handler {
	return &Handler{
		Cfg: &config.Config{
			AppEnv:             "test",
			GitHubClientID:     "test-client-id",
			GitHubClientSecret: "test-client-secret",
			PublicBaseURL:      "http://127.0.0.1:8080",
		},
		Redis: testRedis(t),
		// Built here as New does, rather than left nil: a nil MissCache is
		// valid and remembers nothing, so leaving it out would quietly take
		// the negative cache out of every test that exercises the miss path.
		Misses: authcache.NewMissCache(0),
	}
}

// browserRequest builds a request that looks like a top-level navigation, which
// is what requireBrowserNavigation demands of every provider issue endpoint.
func browserRequest(method, path string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	return req
}

// TestIssueRequiresBrowserNavigation covers the guard shared by every
// provider's issue endpoint. The flow ends in a consent page only a browser can
// render, so a fetch/XHR or API client is turned away with an explanation
// rather than being left with an opaque redirect.
func TestIssueRequiresBrowserNavigation(t *testing.T) {
	handler := newRouter(testHandler(t))

	cases := []struct {
		name    string
		headers map[string]string
	}{
		{"no fetch metadata at all", nil},
		{"fetch/XHR", map[string]string{"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}},
		{"XHR dest only", map[string]string{"Sec-Fetch-Dest": "empty"}},
		{"cors mode only", map[string]string{"Sec-Fetch-Mode": "cors"}},
		{"subresource navigation", map[string]string{"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Mode": "navigate"}},
		{"document but not navigating", map[string]string{"Sec-Fetch-Dest": "document", "Sec-Fetch-Mode": "no-cors"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/auth/github/issue", nil)
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
			}
			// The guard must stop the handler, not merely write alongside it.
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("rejected request still got a redirect to %q", loc)
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == stateCookie && c.Value != "" {
					t.Error("rejected request still set a state cookie")
				}
			}
		})
	}
}

// newRouter mounts only this package's routes, which is all these tests need.
// Verify is mounted alongside them because the real router mounts both — it
// lives in its own method purely so NewRouter can give it its own rate-limit
// budget, not because it is a separate surface.
func newRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	h.VerifyRoutes(r)
	h.Routes(r)
	return r
}

func TestGitHubIssueRedirects(t *testing.T) {
	handler := newRouter(testHandler(t))

	req := browserRequest(http.MethodGet, "/auth/github/issue")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307, got %d", rec.Code)
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parsing Location: %v", err)
	}
	if loc.Host != "github.com" {
		t.Errorf("expected redirect to github.com, got %q", loc.Host)
	}

	q := loc.Query()
	if got := q.Get("client_id"); got != "test-client-id" {
		t.Errorf("expected client_id from config, got %q", got)
	}
	if got := q.Get("redirect_uri"); got != "http://127.0.0.1:8080/auth/github/callback" {
		t.Errorf("unexpected redirect_uri %q", got)
	}
	// No scopes are requested: only the public numeric account ID is needed,
	// so the consent screen asks for nothing beyond identification.
	if scope := q.Get("scope"); scope != "" {
		t.Errorf("expected no OAuth scopes, got %q", scope)
	}

	// The state in the URL must match the state cookie, or the callback can
	// never succeed.
	state := q.Get("state")
	if state == "" {
		t.Fatal("expected a state parameter")
	}
	var found bool
	for _, c := range rec.Result().Cookies() {
		if c.Name != stateCookie {
			continue
		}
		found = true
		gotState, gotIntent := parseStateCookie(c.Value)
		if gotState != state {
			t.Errorf("state cookie %q does not match URL state %q", gotState, state)
		}
		if gotIntent.Name != defaultTokenName {
			t.Errorf("expected the default token name, got %q", gotIntent.Name)
		}
		if len(gotIntent.Permissions) != 0 {
			t.Errorf("expected no permissions requested, got %v", gotIntent.Permissions)
		}
		if !c.HttpOnly {
			t.Error("expected state cookie to be HttpOnly")
		}
	}
	if !found {
		t.Fatalf("expected a %s cookie to be set", stateCookie)
	}
}

func TestGitHubCallbackRejectsBadState(t *testing.T) {
	handler := newRouter(testHandler(t))

	cases := []struct {
		name   string
		cookie *http.Cookie
		query  string
	}{
		{"no cookie", nil, "?state=abc&code=xyz"},
		{"mismatched state", &http.Cookie{Name: stateCookie, Value: "expected"}, "?state=attacker&code=xyz"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/auth/github/callback"+tc.query, nil)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", rec.Code)
			}
		})
	}
}

// TestExchangeRejectsMalformedCodes covers the paths that must fail before any
// database query. A nil DB proves it: if one of these reached the lookup, the
// test would panic rather than pass.
func TestExchangeRejectsMalformedCodes(t *testing.T) {
	handler := newRouter(testHandler(t))

	cases := map[string]string{
		"empty body":        ``,
		"not json":          `nonsense`,
		"missing field":     `{}`,
		"empty handoff":     `{"handoff":""}`,
		"wrong prefix":      `{"handoff":"ngp_looks-like-an-access-token"}`,
		"no prefix at all":  `{"handoff":"abcdef123456"}`,
		"prefix only, bare": `{"handoff":"ngh"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/auth/exchange", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 400 or 401, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestExchangeIsPublic: the SPA has no token yet when it calls this, so the
// endpoint must not sit behind RequireAuth.
func TestExchangeIsPublic(t *testing.T) {
	handler := newRouter(testHandler(t))

	req := httptest.NewRequest(http.MethodPost, "/auth/exchange",
		strings.NewReader(`{"handoff":"ngp_wrong-kind"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	// 401 here means "bad code", not "missing credential" — the tell is that no
	// challenge header is sent, unlike RequireAuth's rejection.
	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Error("exchange should not issue an auth challenge; it must be public")
	}
}

// TestProtectedRoutesAreRegistered pins which /auth endpoints require a token.
// Adding a route to the protected group without a test is easy to miss.
func TestProtectedRoutesAreRegistered(t *testing.T) {
	handler := newRouter(testHandler(t))

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/auth/me"},
		{http.MethodGet, "/auth/tokens"},
		{http.MethodDelete, "/auth/tokens/6ba7b810-9dad-11d1-80b4-00c04fd430c8"},
		{http.MethodPost, "/auth/tokens/6ba7b810-9dad-11d1-80b4-00c04fd430c8/revoke"},
	}

	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected %s %s to require auth (401), got %d", tc.method, tc.path, rec.Code)
			}
		})
	}
}
