package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/db"
	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	srv := &api.Server{DB: gormDB, Cfg: cfg, Redis: redisClient, Toucher: toucher}
	handler := api.NewRouter(srv)

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Start server in a goroutine so we can wait for shutdown signals.
	serverErr := make(chan error, 1)
	go func() {
		log.Printf("listening on :%s (env=%s)", cfg.Port, cfg.AppEnv)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		log.Println("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = httpServer.Shutdown(shutdownCtx)

	// After Shutdown, so the requests it drained have their use recorded too.
	toucher.Flush()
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
