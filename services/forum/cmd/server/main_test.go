package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// freePort asks the kernel for a port nothing is using.
func freePort(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	defer func() { _ = lis.Close() }()
	return fmt.Sprint(lis.Addr().(*net.TCPAddr).Port)
}

// configure sets a complete, valid environment for run and returns the HTTP
// and gRPC ports it will listen on. Tests then break one thing at a time.
func configure(t *testing.T) (httpPort, grpcPort string) {
	t.Helper()
	testdb.New(t) // skips without a test database, and builds the schema

	mr := miniredis.RunT(t)
	httpPort, grpcPort = freePort(t), freePort(t)

	for key, value := range map[string]string{
		"APP_ENV":      "test",
		"DATABASE_URL": os.Getenv(testdb.EnvVar),
		"REDIS_URL":    "redis://" + mr.Addr(),
		"PORT":         httpPort,
		"GRPC_PORT":    grpcPort,
		// Nothing listens on port 1, so auth and chat are both "down" - which
		// is exactly the condition the service must start under, since gRPC
		// dials lazily and peers may come up in any order.
		"AUTH_GRPC_ADDR":         "127.0.0.1:1",
		"CHAT_GRPC_ADDR":         "127.0.0.1:1",
		"INTERNAL_GRPC_SECRET":   "boot-test-secret",
		"AUTH_VERIFY_TIMEOUT_MS": "200",
		"AUTH_VERIFY_RETRIES":    "0",
		// Off unless a test turns them on, whatever the developer's shell says.
		"AMQP_URL":     "",
		"METRICS_PORT": "",
	} {
		t.Setenv(key, value)
	}
	return httpPort, grpcPort
}

// start runs the service in the background and returns a function that stops
// it and reports what run returned.
func start(t *testing.T) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	var once bool
	stop = func() error {
		if once {
			return nil
		}
		once = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("run did not return after its context was cancelled")
			return nil
		}
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

// waitReady polls /readyz until the service answers 200.
func waitReady(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("service did not become ready")
}

// TestServiceBootsServesAndShutsDown is the wiring test: everything the unit
// and handler tests exercise piecemeal, assembled by the real entrypoint and
// reached over real sockets.
func TestServiceBootsServesAndShutsDown(t *testing.T) {
	httpPort, grpcPort := configure(t)
	stop := start(t)

	base := "http://127.0.0.1:" + httpPort
	waitReady(t, base)

	// A public read goes router -> handler -> database and back.
	resp, err := http.Get(base + "/boards")
	if err != nil {
		t.Fatalf("GET /boards: %v", err)
	}
	var boards struct{ Boards []any }
	if err := json.NewDecoder(resp.Body).Decode(&boards); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /boards = %d, decode err %v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	// A write needs auth, which is unreachable. The service must be up
	// regardless, and must call that an outage rather than a bad token.
	req, _ := http.NewRequest(http.MethodPost, base+"/boards", strings.NewReader(`{"slug":"x","name":"x"}`))
	req.Header.Set("Authorization", "Bearer ngp_whatever")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /boards: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a write while auth is unreachable = %d, want 503", resp.StatusCode)
	}

	// The gRPC listener is up, healthy, and guarded by the shared secret.
	conn, err := grpc.NewClient("127.0.0.1:"+grpcPort, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dialling grpc: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	health, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{
		Service: forumv1.ForumService_ServiceDesc.ServiceName,
	})
	if err != nil || health.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("grpc health = %v, %v; want SERVING", health.GetStatus(), err)
	}
	_, err = forumv1.NewForumServiceClient(conn).GetProfiles(ctx, &forumv1.GetProfilesRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("an RPC without the shared secret: code = %s, want UNAUTHENTICATED", status.Code(err))
	}

	if err := stop(); err != nil {
		t.Errorf("run returned %v on a clean shutdown, want nil", err)
	}
	// And it really has let go of the port.
	if _, err := http.Get(base + "/healthz"); err == nil {
		t.Error("the HTTP listener is still accepting after shutdown")
	}
}

// The optional peer and the optional secret are both genuinely optional.
func TestServiceBootsWithoutOptionalPeers(t *testing.T) {
	httpPort, _ := configure(t)
	t.Setenv("CHAT_GRPC_ADDR", "")
	t.Setenv("INTERNAL_GRPC_SECRET", "")
	stop := start(t)

	waitReady(t, "http://127.0.0.1:"+httpPort)
	if err := stop(); err != nil {
		t.Errorf("run returned %v, want nil", err)
	}
}

// Token events only shorten how long a dead token keeps its sockets, so a
// broker that is down must not keep the service from starting, serving or
// stopping.
func TestServiceBootsWithAnUnreachableBroker(t *testing.T) {
	httpPort, _ := configure(t)
	// Nothing listens on port 1.
	t.Setenv("AMQP_URL", "amqp://guest:guest@127.0.0.1:1/")
	stop := start(t)

	waitReady(t, "http://127.0.0.1:"+httpPort)
	if err := stop(); err != nil {
		t.Errorf("run returned %v, want nil", err)
	}
}

// get fetches url and returns its status and body.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

// Metrics are served on a port of their own, which the cluster lets only
// Prometheus reach, and never on the public one. Run twice, as a restart in
// one process would: what run registers it has to let go of again.
func TestServiceServesMetricsOnItsOwnPort(t *testing.T) {
	for attempt := 1; attempt <= 2; attempt++ {
		httpPort, _ := configure(t)
		metricsPort := freePort(t)
		t.Setenv("METRICS_PORT", metricsPort)
		// Any broker URL turns the outbox on, and with it the backlog metrics.
		t.Setenv("AMQP_URL", "amqp://guest:guest@127.0.0.1:1/")
		stop := start(t)

		base := "http://127.0.0.1:" + httpPort
		waitReady(t, base)
		if code, _ := get(t, base+"/boards"); code != http.StatusOK {
			t.Fatalf("attempt %d: GET /boards = %d", attempt, code)
		}

		code, body := get(t, "http://127.0.0.1:"+metricsPort+"/metrics")
		if code != http.StatusOK {
			t.Fatalf("attempt %d: GET /metrics = %d", attempt, code)
		}
		for _, want := range []string{
			"nograph_build_info{",
			`nograph_http_requests_total{code="200",method="GET",route="/boards"}`,
			"nograph_outbox_events 0",
			"nograph_websocket_connections ",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("attempt %d: /metrics does not mention %s", attempt, want)
			}
		}
		if code, _ := get(t, base+"/metrics"); code == http.StatusOK {
			t.Errorf("attempt %d: the public port serves /metrics", attempt)
		}

		if err := stop(); err != nil {
			t.Fatalf("attempt %d: run returned %v, want nil", attempt, err)
		}
		if _, err := http.Get("http://127.0.0.1:" + metricsPort + "/metrics"); err == nil {
			t.Errorf("attempt %d: the metrics listener is still accepting after shutdown", attempt)
		}
	}
}

// A misconfigured service must refuse to start, and say why.
func TestRunRefusesToStartMisconfigured(t *testing.T) {
	cases := []struct {
		name string
		// break changes one thing in an otherwise valid environment.
		breakIt func(t *testing.T, grpcPort string)
		want    string
	}{
		{"missing required variable",
			func(t *testing.T, _ string) { t.Setenv("AUTH_GRPC_ADDR", "") },
			"missing required environment variable: AUTH_GRPC_ADDR"},
		{"unreachable database",
			func(t *testing.T, _ string) {
				t.Setenv("DATABASE_URL", "postgres://nobody:nothing@127.0.0.1:1/nograph?sslmode=disable&connect_timeout=1")
			},
			"database"},
		{"malformed redis url",
			func(t *testing.T, _ string) { t.Setenv("REDIS_URL", "not-a-url") },
			"REDIS_URL"},
		{"malformed amqp url",
			func(t *testing.T, _ string) { t.Setenv("AMQP_URL", "not-a-url") },
			"AMQP_URL"},
		{"unreachable redis",
			func(t *testing.T, _ string) { t.Setenv("REDIS_URL", "redis://127.0.0.1:1") },
			"redis"},
		{"grpc port already taken",
			func(t *testing.T, grpcPort string) {
				lis, err := net.Listen("tcp", ":"+grpcPort)
				if err != nil {
					t.Fatalf("occupying the port: %v", err)
				}
				t.Cleanup(func() { _ = lis.Close() })
			},
			"listening for grpc"},
		{"metrics port already taken",
			func(t *testing.T, _ string) {
				lis, err := net.Listen("tcp", ":0")
				if err != nil {
					t.Fatalf("occupying a port: %v", err)
				}
				t.Cleanup(func() { _ = lis.Close() })
				t.Setenv("METRICS_PORT", fmt.Sprint(lis.Addr().(*net.TCPAddr).Port))
			},
			"listening for metrics"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, grpcPort := configure(t)
			tc.breakIt(t, grpcPort)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			err := run(ctx)
			if err == nil {
				t.Fatal("run started with a broken configuration")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}
