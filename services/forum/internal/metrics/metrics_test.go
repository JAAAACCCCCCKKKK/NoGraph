package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// sampleCount is how many observations a histogram's series holds.
func sampleCount(t *testing.T, o prometheus.Observer) uint64 {
	t.Helper()
	var m dto.Metric
	if err := o.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("reading histogram: %v", err)
	}
	return m.GetHistogram().GetSampleCount()
}

// router is a small application behind HTTP, with a route nested the way the
// feature packages nest theirs.
func router() http.Handler {
	r := chi.NewRouter()
	r.Use(HTTP)
	r.Get("/things/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "thing")
	})
	r.Route("/boards", func(r chi.Router) {
		r.Post("/{slug}/threads", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		})
	})
	r.Get("/silent", func(http.ResponseWriter, *http.Request) {})
	r.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	})
	return r
}

func serve(h http.Handler, method, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code
}

func TestHTTPCountsByRouteTemplateNotPath(t *testing.T) {
	h := router()
	counter := HTTPRequests.WithLabelValues("GET", "/things/{id}", "200")
	hist := HTTPDuration.WithLabelValues("GET", "/things/{id}")
	before, beforeObs := testutil.ToFloat64(counter), sampleCount(t, hist)

	serve(h, "GET", "/things/1")
	serve(h, "GET", "/things/2")

	if got := testutil.ToFloat64(counter) - before; got != 2 {
		t.Errorf("two paths of one route counted %v times under its template, want 2", got)
	}
	if got := sampleCount(t, hist) - beforeObs; got != 2 {
		t.Errorf("observed %d durations, want 2", got)
	}
}

func TestHTTPLabels(t *testing.T) {
	cases := []struct {
		name, method, path string
		labels             []string
	}{
		{"nested route", "POST", "/boards/go/threads", []string{"POST", "/boards/{slug}/threads", "201"}},
		{"nothing written", "GET", "/silent", []string{"GET", "/silent", "200"}},
		{"no such route", "GET", "/wp-login.php", []string{"GET", unmatched, "404"}},
		// chi names no route when the path has none for the method.
		{"no such method", "DELETE", "/things/1", []string{"DELETE", unmatched, "405"}},
		{"made-up method", "BREW", "/things/1", []string{"OTHER", unmatched, "405"}},
	}
	h := router()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := HTTPRequests.WithLabelValues(tc.labels...)
			before := testutil.ToFloat64(counter)
			serve(h, tc.method, tc.path)
			if got := testutil.ToFloat64(counter) - before; got != 1 {
				t.Errorf("%s %s not counted as %v", tc.method, tc.path, tc.labels)
			}
		})
	}
}

// An upgraded socket's request lasts as long as the socket; timing it would
// put hours into a histogram of request latencies.
func TestHTTPLeavesUpgradedSocketsOutOfTheDurations(t *testing.T) {
	h := router()
	counter := HTTPRequests.WithLabelValues("GET", "/ws", "101")
	hist := HTTPDuration.WithLabelValues("GET", "/ws")
	before, beforeObs := testutil.ToFloat64(counter), sampleCount(t, hist)

	serve(h, "GET", "/ws")

	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("upgrade counted %v times, want 1", got)
	}
	if got := sampleCount(t, hist) - beforeObs; got != 0 {
		t.Errorf("upgrade observed %d times in the durations, want 0", got)
	}
}

func TestUnaryServerRecordsTheStatusAnswered(t *testing.T) {
	info := &grpc.UnaryServerInfo{FullMethod: "/test.v1.Svc/Find"}
	counter := GRPCServerHandled.WithLabelValues(info.FullMethod, "NotFound")
	hist := GRPCServerDuration.WithLabelValues(info.FullMethod)
	before, beforeObs := testutil.ToFloat64(counter), sampleCount(t, hist)

	_, err := UnaryServer(context.Background(), nil, info, func(context.Context, any) (any, error) {
		return nil, status.Error(codes.NotFound, "nothing")
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("the handler's error was not passed on: %v", err)
	}
	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("NotFound counted %v times, want 1", got)
	}
	if got := sampleCount(t, hist) - beforeObs; got != 1 {
		t.Errorf("observed %d durations, want 1", got)
	}
}

func TestUnaryClientRecordsEachCall(t *testing.T) {
	const method = "/test.v1.Peer/Ask"
	ok := GRPCClientHandled.WithLabelValues(method, "OK")
	unavailable := GRPCClientHandled.WithLabelValues(method, "Unavailable")
	beforeOK, beforeUnavailable := testutil.ToFloat64(ok), testutil.ToFloat64(unavailable)

	answers := []error{status.Error(codes.Unavailable, "down"), nil}
	for _, answer := range answers {
		err := UnaryClient(context.Background(), method, nil, nil, nil,
			func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return answer })
		if !errors.Is(err, answer) {
			t.Fatalf("the invoker's error was not passed on: %v", err)
		}
	}

	if got := testutil.ToFloat64(unavailable) - beforeUnavailable; got != 1 {
		t.Errorf("Unavailable counted %v times, want 1", got)
	}
	if got := testutil.ToFloat64(ok) - beforeOK; got != 1 {
		t.Errorf("OK counted %v times, want 1", got)
	}
}

func TestServerServesMetricsAndNothingElse(t *testing.T) {
	SetBuildInfo("test-build")
	ts := httptest.NewServer(NewServer().Handler)
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics = %d", resp.StatusCode)
	}
	want := `nograph_build_info{go_version="` + runtime.Version() + `",version="test-build"} 1`
	for _, line := range []string{want, "go_goroutines", "process_resident_memory_bytes"} {
		if !strings.Contains(string(body), line) {
			t.Errorf("/metrics lacks %q", line)
		}
	}

	for _, probe := range []struct{ method, path string }{{"GET", "/"}, {"POST", "/metrics"}} {
		req, _ := http.NewRequest(probe.method, ts.URL+probe.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", probe.method, probe.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("%s %s answered 200; the listener serves GET /metrics alone", probe.method, probe.path)
		}
	}
}

func TestMethodLabel(t *testing.T) {
	for _, m := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE"} {
		if got := methodLabel(m); got != m {
			t.Errorf("methodLabel(%q) = %q", m, got)
		}
	}
	for _, m := range []string{"get", "BREW", ""} {
		if got := methodLabel(m); got != "OTHER" {
			t.Errorf("methodLabel(%q) = %q, want OTHER", m, got)
		}
	}
}

// Outside a chi router there is no route to name.
func TestRouteLabelWithoutARouter(t *testing.T) {
	if got := routeLabel(httptest.NewRequest("GET", "/x", nil)); got != unmatched {
		t.Errorf("routeLabel = %q, want %q", got, unmatched)
	}
}
