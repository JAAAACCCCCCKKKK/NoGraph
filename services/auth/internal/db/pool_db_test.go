package db_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/db"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/testdb"
	"github.com/joho/godotenv"
)

// testDSN finds the test database the same way testdb does, but deliberately
// without calling testdb.New: that drops and recreates the schema, and this
// file runs concurrently with the packages that depend on it. Nothing here
// needs a schema — the pool is what is under test — so a bare connection and
// a SELECT 1 are enough, and nothing is written.
func testDSN(t *testing.T) string {
	t.Helper()

	dsn := os.Getenv(testdb.EnvVar)
	if dsn == "" {
		if wd, err := os.Getwd(); err == nil {
			_ = godotenv.Load(filepath.Join(wd, "..", "..", ".env"))
		}
		dsn = os.Getenv(testdb.EnvVar)
	}
	if dsn == "" {
		t.Skipf("%s is not set; skipping database-backed test", testdb.EnvVar)
	}
	return dsn
}

// TestConcurrentQueriesDoNotChurnConnections pins the pool setting that
// produced a bottleneck nobody could see from outside.
//
// database/sql closes a connection handed back to a full idle pool. With
// MaxIdleConns below MaxOpenConns, a server past that many concurrent queries
// throws a connection away on nearly every one and makes the next borrower pay
// a fresh Postgres handshake. The symptom is throughput that stays flat — or
// falls — as concurrency rises, with a p50 near zero and a p99 in the hundreds
// of milliseconds: it reads like a lock, but it is reconnection. On the
// unauthenticated /auth/verify miss path, the one an anonymous caller can aim
// at the database, that capped the service at roughly 2,300 rps whatever the
// concurrency; matching the two took the same work past 100,000 rps.
//
// Stats().MaxIdleClosed counts exactly those discards, so it is the fix stated
// as an assertion rather than as a benchmark that would be flaky in CI.
func TestConcurrentQueriesDoNotChurnConnections(t *testing.T) {
	gormDB, err := db.New(t.Context(), testDSN(t))
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(gormDB); err != nil {
			t.Errorf("closing: %v", err)
		}
	})

	sqlDB, err := gormDB.DB()
	if err != nil {
		t.Fatalf("accessing pool: %v", err)
	}

	// Well past any sane idle cap, so a mismatch cannot hide.
	const concurrency = 40
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				var n int
				if err := gormDB.Raw("SELECT 1").Scan(&n).Error; err != nil {
					t.Errorf("query: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if closed := sqlDB.Stats().MaxIdleClosed; closed > 0 {
		t.Errorf("the pool discarded %d connections to the idle limit; "+
			"MaxIdleConns is below MaxOpenConns, so a busy server reconnects instead of working", closed)
	}
}
