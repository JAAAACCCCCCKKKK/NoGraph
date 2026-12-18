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
	"syscall"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/db"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/outbox"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/auth/v1"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/rpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// eventsChannel is the Redis pub/sub channel this service's replicas fan
// socket events out through. Distinct from the chat service's, so the two can
// share one Redis.
const eventsChannel = "nograph:forum:events"

// authEventsQueue is the durable RabbitMQ queue this service's replicas share
// for the token events that call for work done once, such as forgetting a
// deleted token. Distinct from the chat service's, so each service gets its
// own copy of every event.
const authEventsQueue = "forum.auth-events"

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

	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("parsing REDIS_URL: %w", err)
	}
	redisClient := redis.NewClient(opts)
	if err := redisClient.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connecting to redis: %w", err)
	}
	defer func() {
		if err := redisClient.Close(); err != nil {
			log.Printf("closing redis client: %v", err)
		}
	}()
	log.Println("connected to redis")

	hub := realtime.NewHub(redisClient, eventsChannel)
	if err := hub.Start(ctx); err != nil {
		return err
	}

	// Peers. Dialling is lazy, so neither needs to be up yet: a peer that is
	// down shows as UNAVAILABLE on the call that needed it.
	authConn, err := rpc.Dial(cfg.AuthGRPCAddr, "")
	if err != nil {
		return fmt.Errorf("dialling auth at %s: %w", cfg.AuthGRPCAddr, err)
	}
	defer func() { _ = authConn.Close() }()
	verifier := authn.New(authv1.NewAuthServiceClient(authConn), authn.Config{
		Timeout:    cfg.VerifyTimeout,
		RetryCount: cfg.VerifyRetries,
	})

	var chat chatv1.ChatServiceClient
	if cfg.ChatGRPCAddr != "" {
		chatConn, err := rpc.Dial(cfg.ChatGRPCAddr, cfg.InternalGRPCSecret)
		if err != nil {
			return fmt.Errorf("dialling chat at %s: %w", cfg.ChatGRPCAddr, err)
		}
		defer func() { _ = chatConn.Close() }()
		chat = chatv1.NewChatServiceClient(chatConn)
	} else {
		log.Println("CHAT_GRPC_ADDR is not set: presence is disabled, and without AMQP_URL so are reply notifications")
	}

	// With a broker, reply notifications go through the outbox: recorded with
	// the reply, relayed to chat through RabbitMQ, and stored in the
	// recipient's inbox even if chat is down when the reply is made. Without
	// one they go to chat's Notify RPC, best effort.
	var notifications *outbox.Outbox
	if cfg.AMQPURL != "" {
		publisher, err := outbox.NewAMQPPublisher(cfg.AMQPURL)
		if err != nil {
			return err
		}
		notifications = outbox.New(gormDB, publisher)

		// For as long as the database is open: deferred after it, so it is
		// taken away before the database is closed.
		backlog := outbox.NewBacklogCollector(gormDB)
		if err := prometheus.Register(backlog); err != nil {
			return fmt.Errorf("registering the outbox backlog metrics: %w", err)
		}
		defer prometheus.Unregister(backlog)

		// A context of its own rather than ctx: the relay has to outlive the
		// shutdown signal, so that notifications recorded by requests still
		// draining are sent before the process exits. It is stopped by the
		// deferred call below, which runs after both servers have drained
		// and before the database is closed.
		relayCtx, stopRelay := context.WithCancel(context.Background())
		relayDone := make(chan struct{})
		go func() {
			defer close(relayDone)
			notifications.Run(relayCtx)
		}()
		defer func() {
			stopRelay()
			<-relayDone
			if err := publisher.Close(); err != nil {
				log.Printf("closing broker connection: %v", err)
			}
		}()
	}

	handler, forumH := api.NewRouter(&api.Server{
		DB: gormDB, Cfg: cfg, Redis: redisClient, Hub: hub, Verifier: verifier, Chat: chat,
		Outbox: notifications,
	})

	// Token events are optional. They shorten how long a token that has been
	// taken away keeps its sockets, and they are how a deleted token's
	// profile is removed. Both consumers reconnect on their own, so the
	// broker need not be up yet, and both stop with ctx.
	if cfg.AMQPURL != "" {
		listener, err := events.NewListener(cfg.AMQPURL, events.DropSockets(hub))
		if err != nil {
			return err
		}
		listener.OnSubscribed = events.CatchUp(hub)
		go listener.Run(ctx)

		worker, err := events.NewWorker(cfg.AMQPURL, events.DeletedTokens(authEventsQueue), events.ForgetDeletedTokens(forumH.ForgetActor))
		if err != nil {
			return err
		}
		go worker.Run(ctx)
	} else {
		log.Println("AMQP_URL is not set: a revoked token keeps its sockets until their next re-verify, a deleted token's profile is kept, and a deleted thread is not announced, so its chat room keeps pointing at it")
	}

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
	if cfg.InternalGRPCSecret == "" {
		log.Println("INTERNAL_GRPC_SECRET is not set: the gRPC surface accepts any caller that can reach it")
	}
	grpcServer := rpc.NewForumServer(gormDB, cfg.InternalGRPCSecret)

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

	// Shutdown drains ordinary requests but does not touch hijacked
	// connections, so open sockets are not waited for: they end when the
	// process does, and clients reconnect to another replica.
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

	// Last, so the drain itself can still be watched.
	if metricsServer != nil {
		if mErr := metricsServer.Shutdown(shutdownCtx); mErr != nil {
			log.Printf("stopping the metrics listener: %v", mErr)
		}
	}
	return err
}
