package health

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
)

// router mounts everything this package serves, the way NewRouter does minus
// the rate limiter.
func router(h *Handler) http.Handler {
	r := chi.NewRouter()
	h.Probes(r)
	h.Routes(r)
	return r
}

func get(t *testing.T, h *Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	router(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// decode reads a response body as generic JSON, since /readyz nests its checks.
func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body %q: %v", rec.Body.String(), err)
	}
	return body
}

// testRedis is a working Redis for the checks to succeed against.
func testRedis(t *testing.T) redis.Cmdable {
	t.Helper()
	srv := miniredis.RunT(t)
	return redis.NewClient(&redis.Options{Addr: srv.Addr()})
}

func TestServiceCard(t *testing.T) {
	rec := get(t, New(nil, nil), "/")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := decode(t, rec)
	if body["status"] != "ok" {
		t.Fatalf("expected status \"ok\", got %q", body["status"])
	}
	if body["name"] != "nograph-auth" {
		t.Errorf("expected the service to name itself, got %q", body["name"])
	}
}

// TestLivenessIgnoresDependencies is the point of splitting the two probes: a
// replica whose database and Redis are both gone is still alive, and failing
// liveness there would have an orchestrator restart it into a crash loop.
func TestLivenessIgnoresDependencies(t *testing.T) {
	rec := get(t, New(nil, nil), "/healthz")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with no dependencies wired, got %d", rec.Code)
	}
	if body := decode(t, rec); body["status"] != "ok" {
		t.Errorf("expected status \"ok\", got %q", body["status"])
	}
}

// TestReadinessFailsWithoutDependencies is the mirror image: the same replica
// must not be sent traffic.
func TestReadinessFailsWithoutDependencies(t *testing.T) {
	rec := get(t, New(nil, nil), "/readyz")

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with no dependencies wired, got %d", rec.Code)
	}

	body := decode(t, rec)
	if body["status"] != "not ready" {
		t.Errorf("expected status \"not ready\", got %q", body["status"])
	}
	checks, ok := body["checks"].(map[string]any)
	if !ok {
		t.Fatalf("expected a checks object, got %v", body["checks"])
	}
	for _, name := range []string{"database", "redis"} {
		if checks[name] != "failed" {
			t.Errorf("expected %s to report failed, got %q", name, checks[name])
		}
	}
}

// TestReadinessReportsEachDependencySeparately: a single boolean would tell an
// operator that something is wrong without saying which half, and the two
// have entirely different fixes.
func TestReadinessReportsEachDependencySeparately(t *testing.T) {
	rec := get(t, New(nil, testRedis(t)), "/readyz")

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while the database is unreachable, got %d", rec.Code)
	}

	checks := decode(t, rec)["checks"].(map[string]any)
	if checks["redis"] != "ok" {
		t.Errorf("expected redis to report ok, got %q", checks["redis"])
	}
	if checks["database"] != "failed" {
		t.Errorf("expected database to report failed, got %q", checks["database"])
	}
}

// TestReadinessDetailIsNotLeaked: the probe is unauthenticated, and driver
// errors name hosts, ports and sometimes credentials. Checks say ok or failed
// and the reason goes to the log.
func TestReadinessDetailIsNotLeaked(t *testing.T) {
	body := get(t, New(nil, nil), "/readyz").Body.String()

	for _, leak := range []string{"dependency is not configured", "dial", "connection"} {
		if strings.Contains(body, leak) {
			t.Errorf("readiness body leaks internal detail %q: %s", leak, body)
		}
	}
}

// TestReadinessIsCached bounds what an unmetered probe endpoint can cost. The
// probes are exempt from the rate limiter, so without this a flood of /readyz
// would be a flood of database pings.
func TestReadinessIsCached(t *testing.T) {
	h := New(nil, testRedis(t))

	if code := get(t, h, "/readyz").Code; code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", code)
	}
	first := h.freshAt

	if code := get(t, h, "/readyz").Code; code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", code)
	}
	if !h.freshAt.Equal(first) {
		t.Error("a second immediate probe re-ran the checks instead of reusing the cached verdict")
	}
}
