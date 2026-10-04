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
	// idle cap means a busy server spends its time reconnecting: every query
	// past the idle cap throws its connection away and the next borrower pays
	// a fresh Postgres handshake. The auth service measured exactly that, and
	// this pool is sized the same way for the same reason.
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
// respect: IgnoreRecordNotFoundError.
//
// "No such row" is the ordinary answer to a request for an ID that does not
// exist, not a fault. Left to the default, GORM writes every one of those at
// error level along with the offending SQL, so anyone can drive error-level
// log volume by asking for things that are not there.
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
