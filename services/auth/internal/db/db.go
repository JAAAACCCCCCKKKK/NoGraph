package db

import (
	"context"
	"fmt"
	"log"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// New opens a GORM connection to the given database URL and verifies
// connectivity with a ping.
//
// Schema changes are owned by the versioned migrations in migrations/; GORM is
// never asked to auto-migrate, so struct tags in internal/models describe the
// schema but do not create it.
func New(ctx context.Context, databaseURL string) (*gorm.DB, error) {
	gormDB, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{
		Logger: newLogger(),
		// Handlers manage their own transactions where they need them.
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	sqlDB, err := gormDB.DB()
	if err != nil {
		return nil, fmt.Errorf("access connection pool: %w", err)
	}

	// MaxIdleConns deliberately equals MaxOpenConns. database/sql closes a
	// returned connection whenever the idle pool is already full, so a lower
	// idle cap means a busy server spends its time reconnecting: past the
	// fifth concurrent query every completed one threw its connection away
	// and the next borrower paid a fresh Postgres handshake. Measured on the
	// unauthenticated /auth/verify miss path - the one request an anonymous
	// caller can aim at the database - a 5-idle/25-open pool held a flat
	// ~2,300 rps whatever the concurrency, with a p99 of 40-165ms; matching
	// the two took the same work to ~100,000 rps at a p99 of 1-2ms. Flat
	// throughput that does not improve with concurrency reads like a lock,
	// but it was this.
	//
	// Idle connections are still released, by time rather than by count:
	// ConnMaxIdleTime returns them after a quiet spell, so a server that goes
	// quiet does not sit on 25 of them, while a busy one keeps what it needs.
	const maxConns = 25
	sqlDB.SetMaxOpenConns(maxConns)
	sqlDB.SetMaxIdleConns(maxConns)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	sqlDB.SetConnMaxLifetime(time.Hour)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return gormDB, nil
}

// newLogger builds the query logger, which differs from GORM's default in one
// respect: IgnoreRecordNotFoundError, emphatically.
//
// "No row has this hash" is the ordinary answer on /auth/verify and in
// authz.authenticate, not a fault. Left to the default, GORM writes every one
// of those at error level along with the offending SQL - so an unauthenticated
// caller can drive error-level log volume at whatever rate the limiter allows,
// and every line written carries the token hash they asked about. That hash is
// the entire credential /auth/verify accepts, so anyone who can read the logs
// could replay one to learn a token's id, usable state and permissions; log
// access must not confer that.
//
// Nothing is lost by silencing it: the callers that care about a miss test for
// gorm.ErrRecordNotFound themselves. Every other error still logs.
func newLogger() logger.Interface {
	return logger.New(log.Default(), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
		Colorful:                  true,
	})
}

// Close releases the underlying connection pool.
func Close(gormDB *gorm.DB) error {
	sqlDB, err := gormDB.DB()
	if err != nil {
		return fmt.Errorf("access connection pool: %w", err)
	}
	return sqlDB.Close()
}
