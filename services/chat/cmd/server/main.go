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

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/health"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/db"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/metrics"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/auth/v1"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/rpc"
	"github.com/redis/go-redis/v9"
)

// eventsChannel is the Redis pub/sub channel this service's replicas fan
// socket events out through. Distinct from the forum service's, so the two can
// share one Redis.
const eventsChannel = "nograph:chat:events"

// authEventsQueue is the durable RabbitMQ queue this service's replicas share
// for the token events that call for work done once, such as forgetting a
// deleted token. Distinct from the forum service's, so each service gets its
// own copy of every event.
const authEventsQueue = "chat.auth-events"

// notificationsQueue is the durable RabbitMQ queue this service's replicas
// share for the notifications the forum sends, each stored once in its
// recipients' inboxes.
const notificationsQueue = "chat.notifications"

// threadEventsQueue is the durable RabbitMQ queue this service's replicas
// share for the forum's thread.deleted events, so that a room attached to a
// deleted thread is detached once, even while this service was down.
const threadEventsQueue = "chat.thread-events"

// sweepEvery is how often each replica clears notifications read more than
// inbox.ReadRetention ago. Any replica may do it; doing it twice is harmless.
const sweepEvery = time.Hour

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

	var forum forumv1.ForumServiceClient
	if cfg.ForumGRPCAddr != "" {
		forumConn, err := rpc.Dial(cfg.ForumGRPCAddr, cfg.InternalGRPCSecret)
		if err != nil {
			return fmt.Errorf("dialling forum at %s: %w", cfg.ForumGRPCAddr, err)
		}
		defer func() { _ = forumConn.Close() }()
		forum = forumv1.NewForumServiceClient(forumConn)
	} else {
		log.Println("FORUM_GRPC_ADDR is not set: thread-attached rooms and display names are disabled")
	}

	handler, chatH := api.NewRouter(&api.Server{
		DB: gormDB, Cfg: cfg, Redis: redisClient, Hub: hub, Verifier: verifier, Forum: forum,
	})

	// Started only now: NewRouter installs the tap that keeps socket
	// subscriptions in step with room membership, and the hub reads it from
	// the moment it starts delivering.
	if err := hub.Start(ctx); err != nil {
		return err
	}

	go chatH.Inbox.RunSweeper(ctx, sweepEvery)

	// The broker is optional. Through it, a token that has been taken away
	// loses its sockets at once, a deleted token is taken out of its rooms,
	// a room whose forum thread is deleted is detached from it, and the
	// forum's notifications arrive even while this service is down.
	// Every consumer reconnects on its own, so the broker need not be up
	// yet, and all of them stop with ctx.
	if cfg.AMQPURL != "" {
		listener, err := events.NewListener(cfg.AMQPURL, events.DropSockets(hub))
		if err != nil {
			return err
		}
		listener.OnSubscribed = events.CatchUp(hub)
		go listener.Run(ctx)

		worker, err := events.NewWorker(cfg.AMQPURL, events.DeletedTokens(authEventsQueue), events.ForgetDeletedTokens(chatH.ForgetActor))
		if err != nil {
			return err
		}
		go worker.Run(ctx)

		notifications, err := events.NewWorker(cfg.AMQPURL, events.Notifications(notificationsQueue),
			events.StoreNotifications(chatH.Inbox.Receive, inbox.ErrInvalid))
		if err != nil {
			return err
		}
		go notifications.Run(ctx)

		threads, err := events.NewWorker(cfg.AMQPURL, events.DeletedThreads(threadEventsQueue),
			events.DetachDeletedThreads(chatH.DetachDeletedThread))
		if err != nil {
			return err
		}
		go threads.Run(ctx)
	} else {
		log.Println("AMQP_URL is not set: a revoked token keeps its sockets until their next re-verify, a deleted token keeps its room memberships, a room keeps pointing at a deleted thread, and notifications arrive only through the Notify RPC")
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
	grpcServer := rpc.NewChatServer(chatH.Inbox, chatH.Presence, cfg.InternalGRPCSecret)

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
