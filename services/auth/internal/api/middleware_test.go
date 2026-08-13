package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// protectedRouter wraps a trivial handler in RequireAuth so the rejection paths
// can be exercised without a database. Every case below must be turned away
// before any query runs, which is why a nil DB is safe here — if one of these
// reached the lookup, the test would panic instead of passing.
func protectedRouter() http.Handler {
	s := testServer()
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(s.RequireAuth)
		r.Get("/protected", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"status": "reached"})
		})
	})
	return r
}

func TestRequireAuthRejectsBeforeTouchingDB(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"no credential at all", func(*http.Request) {}},
		{"empty Authorization", func(r *http.Request) {
			r.Header.Set("Authorization", "")
		}},
		{"wrong scheme", func(r *http.Request) {
			r.Header.Set("Authorization", "Basic ngp_abc")
		}},
		{"bearer without our prefix", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer some-other-token")
		}},
		{"scheme with no token", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer ")
		}},
		{"empty session cookie", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: ""})
		}},
	}

	handler := protectedRouter()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/protected", nil)
			tc.mutate(req)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d", rec.Code)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got == "" {
				t.Error("expected a WWW-Authenticate challenge header")
			}
		})
	}
}

// TestUnauthorizedIsOpaque guards against the rejection reason leaking, which
// would let an attacker distinguish "unknown token" from "revoked" or "expired".
// Every rejection funnels through writeUnauthorized, so testing it directly
// covers all of them without needing a database.
func TestUnauthorizedIsOpaque(t *testing.T) {
	rec := httptest.NewRecorder()
	writeUnauthorized(rec)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	body := strings.ToLower(rec.Body.String())
	for _, leak := range []string{"revoked", "expired", "unknown", "not found", "deleted"} {
		if strings.Contains(body, leak) {
			t.Errorf("response leaks rejection reason %q: %s", leak, rec.Body.String())
		}
	}
}

// TestProtectedRoutesAreRegistered pins which /auth endpoints require a token.
// Adding a route to the protected group without a test is easy to miss.
func TestProtectedRoutesAreRegistered(t *testing.T) {
	handler := NewRouter(testServer())

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/auth/me"},
		{http.MethodPost, "/auth/logout"},
		{http.MethodGet, "/auth/tokens"},
		{http.MethodPost, "/auth/tokens"},
		{http.MethodDelete, "/auth/tokens/6ba7b810-9dad-11d1-80b4-00c04fd430c8"},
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
