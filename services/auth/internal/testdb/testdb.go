// Package testdb provides a real Postgres connection for tests that exercise
// SQL the way production runs it: actual constraints, actual transactions,
// actual concurrency. It is imported only from _test.go files.
//
// Tests using it are opt-in. Set TEST_DATABASE_URL to enable them; without it
// they skip, so `go test ./...` still passes on a machine with no database.
//
//	TEST_DATABASE_URL=postgres://user:pass@127.0.0.1:5432/nograph_auth_test?sslmode=disable go test ./...
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// EnvVar names the connection string for the test database.
const EnvVar = "TEST_DATABASE_URL"

var (
	once      sync.Once
	shared    *gorm.DB
	setupErr  error
	setupOnce = &once
)

// New returns a connection to the test database with a freshly applied schema,
// or skips the test if TEST_DATABASE_URL is unset.
//
// The schema is rebuilt once per test binary; New truncates every table on each
// call, so tests start from empty without paying to re-run migrations.
func New(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := os.Getenv(EnvVar)
	if dsn == "" {
		// Fall back to the repo's .env, so the variable can live alongside the
		// app's own configuration instead of only in the shell. Tests run from
		// their package directory, hence the explicit path.
		if root, err := repoRoot(); err == nil {
			_ = godotenv.Load(filepath.Join(root, ".env"))
		}
		dsn = os.Getenv(EnvVar)
	}
	if dsn == "" {
		t.Skipf("%s is not set; skipping database-backed test", EnvVar)
	}

	if err := guardTestDatabase(dsn); err != nil {
		t.Fatalf("refusing to run: %v", err)
	}

	setupOnce.Do(func() { shared, setupErr = connectAndMigrate(dsn) })
	if setupErr != nil {
		t.Fatalf("preparing test database: %v", setupErr)
	}

	truncateAll(t, shared)
	return shared
}

// guardTestDatabase refuses to touch a database whose name does not mark it as
// disposable. New drops and recreates the public schema, so pointing this at a
// development or production database would destroy it.
func guardTestDatabase(dsn string) error {
	parsed, err := url.Parse(dsn)
	if err != nil {
		return fmt.Errorf("parsing %s: %w", EnvVar, err)
	}

	name := strings.TrimPrefix(parsed.Path, "/")
	if !strings.Contains(strings.ToLower(name), "test") {
		return fmt.Errorf(
			"database %q is not named as a test database; %s must point at a database with \"test\" in its name, because the schema is dropped and recreated",
			name, EnvVar,
		)
	}
	return nil
}

func connectAndMigrate(dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}

	// Mirror internal/db's pool, MaxIdleConns above all. Left at
	// database/sql's defaults this connection keeps two idle connections and
	// closes every other one it is handed back, so any test that puts
	// concurrent load through the handlers measures Postgres handshakes
	// rather than the code under test - and would go on reporting a
	// bottleneck the service itself no longer has.
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("accessing connection pool: %w", err)
	}
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(25)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)

	if err := lockDatabase(sqlDB); err != nil {
		return nil, err
	}

	// Start from a known-empty schema so a stale table from an older migration
	// can never make a test pass or fail spuriously.
	if err := db.Exec(`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;`).Error; err != nil {
		return nil, fmt.Errorf("resetting schema: %w", err)
	}

	files, err := migrationFiles()
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		sqlBytes, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", file, err)
		}
		if err := db.Exec(string(sqlBytes)).Error; err != nil {
			return nil, fmt.Errorf("applying %s: %w", filepath.Base(file), err)
		}
	}

	return db, nil
}

// lockKey is an arbitrary constant naming the advisory lock below. Every
// NoGraph service uses its own test database, so they never contend for it.
const lockKey = 7274_0001

// lockConn holds the advisory lock for the life of the test binary. It is
// never released explicitly: Postgres drops the lock when the connection
// closes, which is when the process exits.
var lockConn *sql.Conn

// lockDatabase makes the test binaries of different packages take turns.
//
// `go test ./...` runs each package as its own process, several at once, and
// every one that uses this package drops and rebuilds the same schema. Two of
// them doing that concurrently destroy each other's tables mid-test, and the
// failures look like anything but what they are. A session-level advisory
// lock, taken before the schema is touched and held until the process exits,
// serialises them on the database itself - so plain `go test ./...` is safe,
// with no -p 1 to remember.
func lockDatabase(sqlDB *sql.DB) error {
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("reserving a connection for the test lock: %w", err)
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		_ = conn.Close()
		return fmt.Errorf("taking the test database lock: %w", err)
	}
	lockConn = conn
	return nil
}

// migrationFiles returns the .up.sql files in version order. Running the real
// migrations, rather than GORM AutoMigrate, means these tests exercise the
// same DDL that production does — including the partial and composite indices
// that struct tags cannot express.
func migrationFiles() ([]string, error) {
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}

	matches, err := filepath.Glob(filepath.Join(root, "migrations", "*.up.sql"))
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no migrations found under %s", filepath.Join(root, "migrations"))
	}

	// Lexical order matches version order given the zero-padded NNNNNN prefix.
	sort.Strings(matches)
	return matches, nil
}

// repoRoot walks up from the working directory to the directory holding go.mod,
// so tests find migrations/ regardless of which package they run from.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate go.mod above %s", dir)
		}
		dir = parent
	}
}

// truncateAll empties every table, leaving the schema in place. CASCADE follows
// the foreign keys, so order does not matter.
// seededTables hold reference data written by migrations rather than by tests.
// Truncating them would empty a catalog that nothing re-populates, since
// migrations run once per test binary — so they are left alone, exactly as the
// schema itself is. Rows tests insert here would leak between tests, so treat
// these as read-only from a test's point of view.
var seededTables = map[string]bool{
	"permissions": true,
}

func truncateAll(t *testing.T, db *gorm.DB) {
	t.Helper()

	var tables []string
	if err := db.Raw(
		`SELECT tablename FROM pg_tables WHERE schemaname = 'public'`,
	).Scan(&tables).Error; err != nil {
		t.Fatalf("listing tables: %v", err)
	}

	quoted := make([]string, 0, len(tables))
	for _, table := range tables {
		if seededTables[table] {
			continue
		}
		quoted = append(quoted, `"`+table+`"`)
	}
	if len(quoted) == 0 {
		return
	}

	stmt := fmt.Sprintf("TRUNCATE %s RESTART IDENTITY CASCADE", strings.Join(quoted, ", "))
	if err := db.Exec(stmt).Error; err != nil {
		t.Fatalf("truncating: %v", err)
	}
}
