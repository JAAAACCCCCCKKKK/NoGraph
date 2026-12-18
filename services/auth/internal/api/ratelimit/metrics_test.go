package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

// Each refusal is counted under the scope of the budget that refused it.
func TestRefusalsAreCountedByScope(t *testing.T) {
	shared := testRedis(t)
	unscoped := limitedRouter(t, Config{RequestsPerSecond: 0.0001, Burst: 1, Redis: shared})
	verify := limitedRouter(t, Config{Scope: "verify", RequestsPerSecond: 0.0001, Burst: 1, Redis: shared})
	defaults := metrics.RateLimitRejections.WithLabelValues("default")
	verifies := metrics.RateLimitRejections.WithLabelValues("verify")
	defaultsBefore, verifiesBefore := testutil.ToFloat64(defaults), testutil.ToFloat64(verifies)

	ping := func(h http.Handler) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
		return rec.Code
	}
	for _, h := range []http.Handler{unscoped, unscoped, unscoped, verify, verify} {
		ping(h)
	}

	if got := testutil.ToFloat64(defaults) - defaultsBefore; got != 2 {
		t.Errorf("default refusals counted %v, want 2", got)
	}
	if got := testutil.ToFloat64(verifies) - verifiesBefore; got != 1 {
		t.Errorf("verify refusals counted %v, want 1", got)
	}
}

// Admitted, but not unnoticed: a limiter that cannot ask Redis is counted.
func TestUnmeteredRequestsAreCounted(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	s := newRedisStore(client, Config{Scope: "down", RequestsPerSecond: 1, Burst: 1, IdleTTL: time.Minute})
	errs := metrics.RateLimitErrors.WithLabelValues("down")
	before := testutil.ToFloat64(errs)

	if allowed, _ := s.allow("k"); !allowed {
		t.Fatal("not admitted with Redis down")
	}
	if got := testutil.ToFloat64(errs) - before; got != 1 {
		t.Errorf("unmetered requests counted %v, want 1", got)
	}
}
