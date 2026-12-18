package main

import (
	"bytes"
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

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/auth/v1"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/events/v1"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/testdb"
	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// redisEnvVar names a real Redis for the tests that start the whole service.
//
// These cannot use the in-memory stand-in the other packages use: startup
// checks the server's version, and the stand-in does not report one. Like the
// database tests they skip when it is unset, and CI treats a skip as a
// failure.
//
//	TEST_REDIS_URL=redis://127.0.0.1:6379/15
const redisEnvVar = "TEST_REDIS_URL"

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

// configure sets a complete, valid environment for run and returns the
// database it points at and the ports it will listen on. Tests then break
// one thing at a time.
func configure(t *testing.T) (db *gorm.DB, httpPort, grpcPort string) {
	t.Helper()
	db = testdb.New(t) // skips without a test database; also loads .env

	redisURL := os.Getenv(redisEnvVar)
	if redisURL == "" {
		t.Skipf("%s is not set; skipping the test that starts the whole service", redisEnvVar)
	}

	httpPort, grpcPort = freePort(t), freePort(t)
	for key, value := range map[string]string{
		"APP_ENV":              "test",
		"DATABASE_URL":         os.Getenv(testdb.EnvVar),
		"REDIS_URL":            redisURL,
		"GITHUB_CLIENT_ID":     "boot-test-client",
		"GITHUB_CLIENT_SECRET": "boot-test-secret",
		"GOOGLE_CLIENT_ID":     "",
		"GOOGLE_CLIENT_SECRET": "",
		// Off unless a test turns them on, whatever the developer's shell says.
		"AMQP_URL":     "",
		"METRICS_PORT": "",
		"PORT":         httpPort,
		"GRPC_PORT":    grpcPort,
		// The Redis is shared between runs, and so are its rate-limit
		// buckets for 127.0.0.1. Wide enough that a rerun cannot trip them.
		"RATE_LIMIT_RPS":   "1000",
		"RATE_LIMIT_BURST": "1000",
	} {
		t.Setenv(key, value)
	}
	return db, httpPort, grpcPort
}

// start runs the service in the background and returns a function that stops
// it and reports what run returned.
func start(t *testing.T) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	var stopped bool
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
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

// seedToken writes a token row directly, the way no API can, and returns its
// plaintext and ID.
func seedToken(t *testing.T, db *gorm.DB, permissions ...string) (plaintext string, id string) {
	t.Helper()

	user := models.User{}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("seeding user: %v", err)
	}
	secret, err := srvauth.NewPAT()
	if err != nil {
		t.Fatalf("minting token: %v", err)
	}
	token := models.APIToken{
		UserID: user.ID, Name: "boot test",
		Prefix: secret.Plaintext[:12], TokenHash: srvauth.HashToken(secret.Plaintext),
	}
	if err := db.Create(&token).Error; err != nil {
		t.Fatalf("seeding token: %v", err)
	}
	for _, name := range permissions {
		if err := db.Exec(
			`INSERT INTO token_permissions (token_id, permission_id) SELECT ?, id FROM permissions WHERE name = ?`,
			token.ID, name,
		).Error; err != nil {
			t.Fatalf("granting %s: %v", name, err)
		}
	}
	return secret.Plaintext, token.ID.String()
}

// httpVerify asks POST /auth/verify about a hash.
func httpVerify(t *testing.T, base, hash string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"hash": hash})
	resp, err := http.Post(base+"/auth/verify", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /auth/verify: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestServiceBootsServesAndShutsDown is the wiring test: the real entrypoint,
// a real Postgres and a real Redis, reached over real sockets on both
// transports.
//
// Its main assertion is parity. HTTP verify and gRPC verify are one
// implementation behind two listeners, and the rest of the platform depends
// on them never disagreeing - so each kind of token is asked about both ways.
func TestServiceBootsServesAndShutsDown(t *testing.T) {
	db, httpPort, grpcPort := configure(t)
	stop := start(t)

	base := "http://127.0.0.1:" + httpPort
	waitReady(t, base)

	conn, err := grpc.NewClient("127.0.0.1:"+grpcPort, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dialling grpc: %v", err)
	}
	defer func() { _ = conn.Close() }()
	rpcClient := authv1.NewAuthServiceClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	health, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{
		Service: authv1.AuthService_ServiceDesc.ServiceName,
	})
	if err != nil || health.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("grpc health = %v, %v; want SERVING", health.GetStatus(), err)
	}

	// A live token carrying a permission another service enforces.
	plaintext, tokenID := seedToken(t, db, models.PermForumModerate)
	hash := srvauth.HashToken(plaintext)

	code, body := httpVerify(t, base, hash)
	if code != http.StatusOK || body["id"] != tokenID || body["usable"] != true {
		t.Errorf("HTTP verify of a live token = %d %v", code, body)
	}
	resp, err := rpcClient.VerifyToken(ctx, &authv1.VerifyTokenRequest{Hash: hash})
	if err != nil {
		t.Fatalf("gRPC verify of a live token: %v", err)
	}
	if resp.GetId() != tokenID || !resp.GetUsable() {
		t.Errorf("gRPC verify = id %s usable %v, want %s usable", resp.GetId(), resp.GetUsable(), tokenID)
	}
	if got := resp.GetPermissions(); len(got) != 1 || got[0] != models.PermForumModerate {
		t.Errorf("gRPC permissions = %v, want [%s]", got, models.PermForumModerate)
	}
	// The plaintext, sent by mistake where a hash belongs, is refused rather
	// than looked up.
	if _, err := rpcClient.VerifyToken(ctx, &authv1.VerifyTokenRequest{Hash: plaintext}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("gRPC verify of a plaintext token: code = %s, want INVALID_ARGUMENT", status.Code(err))
	}

	// An unknown hash: 401 one way, NOT_FOUND the other.
	unknown := srvauth.HashToken("ngp_no_such_token")
	if code, _ := httpVerify(t, base, unknown); code != http.StatusUnauthorized {
		t.Errorf("HTTP verify of an unknown hash = %d, want 401", code)
	}
	if _, err := rpcClient.VerifyToken(ctx, &authv1.VerifyTokenRequest{Hash: unknown}); status.Code(err) != codes.NotFound {
		t.Errorf("gRPC verify of an unknown hash: code = %s, want NOT_FOUND", status.Code(err))
	}

	// A suspended token: 403 one way, OK with usable false the other, and
	// both still name the actor.
	held, heldID := seedToken(t, db)
	if err := db.Model(&models.APIToken{}).Where("id = ?", heldID).Update("suspended", true).Error; err != nil {
		t.Fatalf("suspending: %v", err)
	}
	heldHash := srvauth.HashToken(held)
	if code, body := httpVerify(t, base, heldHash); code != http.StatusForbidden || body["id"] != heldID || body["usable"] != false {
		t.Errorf("HTTP verify of a suspended token = %d %v", code, body)
	}
	resp, err = rpcClient.VerifyToken(ctx, &authv1.VerifyTokenRequest{Hash: heldHash})
	if err != nil || resp.GetUsable() || resp.GetId() != heldID {
		t.Errorf("gRPC verify of a suspended token = %v, %v; want OK naming %s with usable false", resp, err, heldID)
	}

	// The token itself works against the HTTP API it was issued for.
	req, _ := http.NewRequest(http.MethodGet, base+"/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	me, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /auth/me: %v", err)
	}
	_ = me.Body.Close()
	if me.StatusCode != http.StatusOK {
		t.Errorf("GET /auth/me with a live token = %d, want 200", me.StatusCode)
	}

	if err := stop(); err != nil {
		t.Errorf("run returned %v on a clean shutdown, want nil", err)
	}
	if _, err := http.Get(base + "/healthz"); err == nil {
		t.Error("the HTTP listener is still accepting after shutdown")
	}
	if _, err := rpcClient.VerifyToken(context.Background(), &authv1.VerifyTokenRequest{Hash: hash}); status.Code(err) != codes.Unavailable {
		t.Errorf("gRPC after shutdown: code = %s, want UNAVAILABLE", status.Code(err))
	}
}

// amqpEnvVar names a real RabbitMQ for the test that publishes through one.
// It skips when unset, and CI treats a skip as a failure.
//
//	TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/
const amqpEnvVar = "TEST_AMQP_URL"

// TestServiceAnnouncesARevocation is the events wiring test: a revocation
// made through the real HTTP API reaches a subscriber on the real broker, by
// way of the outbox and the relay that run starts.
func TestServiceAnnouncesARevocation(t *testing.T) {
	db, httpPort, _ := configure(t)
	brokerURL := os.Getenv(amqpEnvVar)
	if brokerURL == "" {
		t.Skipf("%s is not set; skipping the test that publishes through a broker", amqpEnvVar)
	}
	t.Setenv("AMQP_URL", brokerURL)

	// Subscribed before the service starts, exactly as forum and chat do it,
	// so the exchange exists whichever side declares it first.
	conn, err := amqp.Dial(brokerURL)
	if err != nil {
		t.Fatalf("connecting to the broker: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	if err := ch.ExchangeDeclare(events.Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the exchange: %v", err)
	}
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatalf("declaring a queue: %v", err)
	}
	if err := ch.QueueBind(queue.Name, "token.*", events.Exchange, false, nil); err != nil {
		t.Fatalf("binding the queue: %v", err)
	}
	deliveries, err := ch.Consume(queue.Name, "", true, true, false, false, nil)
	if err != nil {
		t.Fatalf("subscribing: %v", err)
	}

	stop := start(t)
	base := "http://127.0.0.1:" + httpPort
	waitReady(t, base)

	moderator, _ := seedToken(t, db, models.PermTokensRevoke)
	_, targetID := seedToken(t, db)

	req, _ := http.NewRequest(http.MethodPost, base+"/auth/tokens/"+targetID+"/revoke", nil)
	req.Header.Set("Authorization", "Bearer "+moderator)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST revoke: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke = %d, want 200", resp.StatusCode)
	}

	// Other packages' tests share the broker, so skip anything that is not
	// about this token.
	deadline := time.After(10 * time.Second)
	for found := false; !found; {
		select {
		case delivery := <-deliveries:
			var event eventsv1.TokenEvent
			if proto.Unmarshal(delivery.Body, &event) != nil || event.GetTokenId() != targetID {
				continue
			}
			if delivery.RoutingKey != "token.revoked" || event.GetType() != events.TokenRevoked {
				t.Errorf("received %v under %q, want a revocation", event.GetType(), delivery.RoutingKey)
			}
			found = true
		case <-deadline:
			t.Fatal("the revocation was never announced")
		}
	}

	// Sent and confirmed, so nothing is left behind to send again.
	var pending int64
	for range 100 {
		if err := db.Table("outbox_events").Count(&pending).Error; err != nil {
			t.Fatalf("counting the outbox: %v", err)
		}
		if pending == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pending != 0 {
		t.Errorf("%d event(s) still in the outbox after being published", pending)
	}

	if err := stop(); err != nil {
		t.Errorf("run returned %v on a clean shutdown, want nil", err)
	}
}

// A misconfigured service must refuse to start, and say why.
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
		_, httpPort, _ := configure(t)
		metricsPort := freePort(t)
		t.Setenv("METRICS_PORT", metricsPort)
		// Any broker URL turns the outbox on, and with it the backlog
		// metrics. Nothing listens on port 1, and nothing needs to.
		t.Setenv("AMQP_URL", "amqp://guest:guest@127.0.0.1:1/")
		stop := start(t)

		base := "http://127.0.0.1:" + httpPort
		waitReady(t, base)
		if code, _ := get(t, base+"/healthz"); code != http.StatusOK {
			t.Fatalf("attempt %d: GET /healthz = %d", attempt, code)
		}

		code, body := get(t, "http://127.0.0.1:"+metricsPort+"/metrics")
		if code != http.StatusOK {
			t.Fatalf("attempt %d: GET /metrics = %d", attempt, code)
		}
		for _, want := range []string{
			"nograph_build_info{",
			`nograph_http_requests_total{code="200",method="GET",route="/healthz"}`,
			"nograph_outbox_events ",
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

func TestRunRefusesToStartMisconfigured(t *testing.T) {
	cases := []struct {
		name string
		// breakIt changes one thing in an otherwise valid environment.
		breakIt func(t *testing.T, grpcPort string)
		want    string
	}{
		{"missing required variable",
			func(t *testing.T, _ string) { t.Setenv("GITHUB_CLIENT_SECRET", "") },
			"missing required environment variable: GITHUB_CLIENT_SECRET"},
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
			_, _, grpcPort := configure(t)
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
