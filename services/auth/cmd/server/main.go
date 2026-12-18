package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/db"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/rpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

// run is the whole process: it returns when parent is cancelled, when a
// shutdown signal arrives, or when a server fails. Taking the context is what
// lets a test start the service and stop it again without sending a signal.
func run(parent context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	metrics.SetBuildInfo(health.Version)

	gormDB, err := db.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer func() {
		if err := db.Close(gormDB); err != nil {
			log.Printf("closing database: %v", err)
		}
	}()
	log.Println("connected to database")

	// REDIS_URL is required (see internal/config), so this always connects -
	// there is no in-process fallback for rate limiting or the auth cache.
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("parsing REDIS_URL: %w", err)
	}
	redisClient := redis.NewClient(opts)
	if err := redisClient.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connecting to redis: %w", err)
	}
	if err := requireMinRedisVersion(ctx, redisClient, 5); err != nil {
		return err
	}
	defer func() {
		if err := redisClient.Close(); err != nil {
			log.Printf("closing redis client: %v", err)
		}
	}()
	log.Println("connected to redis")

	// Built here rather than left to NewRouter so shutdown can drain the last
	// batch of last_used_at writes; see authz.Toucher.
	toucher := authz.NewToucher(gormDB)

	// One handler behind both transports, so HTTP and gRPC verify through the
	// same miss cache rather than each remembering half the misses.
	authH := auth.New(gormDB, cfg, redisClient, toucher)

	// Token events are optional. With a broker configured, suspensions,
	// revocations and deletions are announced so that forum and chat can
	// drop the token's sockets at once; without one they find out on their
	// next re-verify.
	if cfg.AMQPURL != "" {
		publisher, err := events.NewAMQPPublisher(cfg.AMQPURL)
		if err != nil {
			return err
		}
		outbox := events.NewOutbox(gormDB, publisher)
		authH.Events = outbox

		// For as long as the database is open: deferred after it, so it is
		// taken away before the database is closed.
		backlog := events.NewBacklogCollector(gormDB)
		if err := prometheus.Register(backlog); err != nil {
			return fmt.Errorf("registering the outbox backlog metrics: %w", err)
		}
		defer prometheus.Unregister(backlog)

		// A context of its own rather than ctx: the relay has to outlive the
		// shutdown signal, so that events recorded by requests still
		// draining are sent before the process exits. It is stopped by the
		// deferred call below, which runs after both servers have drained
		// and before the database is closed.
		relayCtx, stopRelay := context.WithCancel(context.Background())
		relayDone := make(chan struct{})
		go func() {
			defer close(relayDone)
			outbox.Run(relayCtx)
		}()
		defer func() {
			stopRelay()
			<-relayDone
			if err := publisher.Close(); err != nil {
				log.Printf("closing broker connection: %v", err)
			}
		}()
		log.Println("publishing token events to RabbitMQ")
	} else {
		log.Println("AMQP_URL is not set: token events are not published")
	}

	srv := &api.Server{DB: gormDB, Cfg: cfg, Redis: redisClient, Toucher: toucher, Auth: authH}
	handler := api.NewRouter(srv)

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Bound before either server starts, so a port already in use fails
	// startup instead of leaving the process half serving.
	grpcListener, err := net.Listen("tcp", ":"+cfg.GRPCPort)
	if err != nil {
		return fmt.Errorf("listening for grpc on :%s: %w", cfg.GRPCPort, err)
	}
	grpcServer := rpc.NewServer(authH)

	// Bound now too, for the same reason. Without a port there is no metrics
	// listener at all, rather than one on a default that might be published.
	var (
		metricsServer   *http.Server
		metricsListener net.Listener
	)
	if cfg.MetricsPort != "" {
		metricsListener, err = net.Listen("tcp", ":"+cfg.MetricsPort)
		if err != nil {
			_ = grpcListener.Close()
			return fmt.Errorf("listening for metrics on :%s: %w", cfg.MetricsPort, err)
		}
		metricsServer = metrics.NewServer()
	} else {
		log.Println("METRICS_PORT is not set: no metrics are served")
	}

	if len(cfg.TrustedProxies) == 0 {
		log.Println("TRUSTED_PROXIES is not set: forwarding headers are ignored and clients are told apart by the address they connect from; behind a reverse proxy, that is the proxy's")
	} else {
		log.Printf("believing X-Forwarded-For from %v", cfg.TrustedProxies)
	}

	// Start both servers in goroutines so we can wait for shutdown signals.
	serverErr := make(chan error, 3)
	if metricsServer != nil {
		go func() {
			log.Printf("metrics listening on :%s", cfg.MetricsPort)
			if err := metricsServer.Serve(metricsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- fmt.Errorf("metrics server: %w", err)
			}
		}()
	}
	go func() {
		log.Printf("grpc listening on :%s", cfg.GRPCPort)
		if err := grpcServer.Serve(grpcListener); err != nil {
			serverErr <- fmt.Errorf("grpc server: %w", err)
		}
	}()
	go func() {
		log.Printf("listening on :%s (env=%s)", cfg.Port, cfg.AppEnv)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		grpcServer.Stop()
		if metricsServer != nil {
			_ = metricsServer.Close()
		}
		return err
	case <-ctx.Done():
		log.Println("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = httpServer.Shutdown(shutdownCtx)

	// GracefulStop waits for in-flight calls with no deadline of its own, so
	// it is raced against the same budget and cut short if it overruns.
	drained := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(drained)
	}()
	select {
	case <-drained:
	case <-shutdownCtx.Done():
		grpcServer.Stop()
	}

	// After both have drained, so the requests they served have their use
	// recorded too.
	toucher.Flush()

	// Last, so the drain itself can still be watched.
	if metricsServer != nil {
		if mErr := metricsServer.Shutdown(shutdownCtx); mErr != nil {
			log.Printf("stopping the metrics listener: %v", mErr)
		}
	}
	return err
}

// requireMinRedisVersion fails startup on a Redis server older than
// minMajor. ratelimit's token-bucket script calls TIME before writing, which
// only works from Redis 5.0 (script-effects replication) onward - on older
// servers it fails outright with "Write commands not allowed after non
// deterministic commands" on the first request that reaches it, rather than
// at startup.
func requireMinRedisVersion(ctx context.Context, client redis.Cmdable, minMajor int) error {
	info, err := client.Info(ctx, "server").Result()
	if err != nil {
		return fmt.Errorf("reading redis server info: %w", err)
	}
	return checkRedisVersionInfo(info, minMajor)
}

// checkRedisVersionInfo is requireMinRedisVersion's parsing half, split out
// so it can be tested against canned INFO output without a Redis server.
func checkRedisVersionInfo(info string, minMajor int) error {
	for _, line := range strings.Split(info, "\r\n") {
		v, ok := strings.CutPrefix(line, "redis_version:")
		if !ok {
			continue
		}
		var major int
		if _, err := fmt.Sscanf(v, "%d.", &major); err != nil {
			return fmt.Errorf("parsing redis_version %q: %w", v, err)
		}
		if major < minMajor {
			return fmt.Errorf("redis server version %s is below the required %d.0", v, minMajor)
		}
		return nil
	}
	return errors.New("redis INFO server output did not include redis_version")
}
