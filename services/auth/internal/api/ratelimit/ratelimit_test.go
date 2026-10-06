package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
)

// testRedis spins up an in-memory Redis stand-in for tests, since Config.Redis
// is required and there is no in-process store to fall back to.
func testRedis(t *testing.T) redis.Cmdable {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func limitedRouter(t *testing.T, cfg Config) http.Handler {
	t.Helper()
	if cfg.Redis == nil {
		cfg.Redis = testRedis(t)
	}
	r := chi.NewRouter()
	r.Use(Limit(cfg))
	r.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return r
}

func TestLimitAllowsUpToBurstThenRejects(t *testing.T) {
	handler := limitedRouter(t, Config{RequestsPerSecond: 1, Burst: 3})

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("expected a Retry-After header")
	}
}

func TestLimitKeysByIPIndependently(t *testing.T) {
	handler := limitedRouter(t, Config{RequestsPerSecond: 1, Burst: 1})

	for _, addr := range []string{"10.0.0.1:1", "10.0.0.2:1"} {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("addr %s: expected 200, got %d", addr, rec.Code)
		}
	}
}

func TestWriteRateLimitedSetsRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteRateLimited(rec, 2500*time.Millisecond)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Errorf("expected Retry-After rounded up to 3, got %q", got)
	}
}

// TestScopeSeparatesBudgets pins what Config.Scope buys, and it is not a
// nicety: two Limits mounted side by side derive the same rate-limit key for
// the same caller — an unauthenticated request keys on IP in both — so without
// a scope they would share one Redis bucket, and the one with the smaller
// budget would silently cap the other. That is exactly the shape of the
// global limiter and /auth/verify's dedicated one.
func TestScopeSeparatesBudgets(t *testing.T) {
	shared := testRedis(t)

	tight := limitedRouter(t, Config{Scope: "tight", RequestsPerSecond: 0.0001, Burst: 1, Redis: shared})
	roomy := limitedRouter(t, Config{Scope: "roomy", RequestsPerSecond: 100, Burst: 50, Redis: shared})

	ping := func(handler http.Handler) int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
		return rec.Code
	}

	// Spend the tight budget completely.
	if code := ping(tight); code != http.StatusOK {
		t.Fatalf("first tight request: expected 200, got %d", code)
	}
	if code := ping(tight); code != http.StatusTooManyRequests {
		t.Fatalf("second tight request: expected the budget spent (429), got %d", code)
	}

	// The roomy budget belongs to the same IP and the same Redis, and must be
	// untouched by that.
	for i := range 10 {
		if code := ping(roomy); code != http.StatusOK {
			t.Fatalf("roomy request %d: expected 200, got %d — the buckets merged", i, code)
		}
	}
}

// TestUnscopedLimitsShareOneBucket is the other half of the same fact, kept so
// the default is documented rather than merely inherited: an empty Scope means
// "the un-namespaced keyspace", which is one bucket however many Limits use it.
func TestUnscopedLimitsShareOneBucket(t *testing.T) {
	shared := testRedis(t)

	first := limitedRouter(t, Config{RequestsPerSecond: 0.0001, Burst: 1, Redis: shared})
	second := limitedRouter(t, Config{RequestsPerSecond: 0.0001, Burst: 1, Redis: shared})

	rec := httptest.NewRecorder()
	first.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	second.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("expected the second, unscoped limiter to draw on the same bucket, got %d", rec.Code)
	}
}
