package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func limitedRouter(cfg Config) http.Handler {
	r := chi.NewRouter()
	r.Use(Limit(cfg))
	r.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return r
}

func TestLimitAllowsUpToBurstThenRejects(t *testing.T) {
	handler := limitedRouter(Config{RequestsPerSecond: 1, Burst: 3})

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
	handler := limitedRouter(Config{RequestsPerSecond: 1, Burst: 1})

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

func TestStoreSweepEvictsIdleKeys(t *testing.T) {
	s := newMemoryStore(Config{RequestsPerSecond: 1, Burst: 1, IdleTTL: time.Minute})
	s.allow("stale")
	s.entries["stale"].lastSeen = time.Now().Add(-2 * time.Minute)
	s.allow("fresh")

	s.sweep(time.Now())

	if _, ok := s.entries["stale"]; ok {
		t.Error("expected stale key to be evicted")
	}
	if _, ok := s.entries["fresh"]; !ok {
		t.Error("expected fresh key to survive sweep")
	}
}
