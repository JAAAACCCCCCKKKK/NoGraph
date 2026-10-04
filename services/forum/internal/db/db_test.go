package db

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// captureLog redirects the standard logger - which is where newLogger writes -
// for the duration of one call, and returns whatever was written.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()

	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })

	fn()
	return buf.String()
}

// "No such row" is the ordinary answer to a request for an ID that does not
// exist. Under GORM's default logger each one is written at error level with
// its SQL, so anyone can drive error-level log volume by asking for things
// that are not there.
//
// The Trace call below is exactly the one GORM makes after a Take that matched
// nothing.
func TestARowThatIsNotThereIsNotLogged(t *testing.T) {
	out := captureLog(t, func() {
		newLogger().Trace(context.Background(), time.Now(),
			func() (string, int64) { return `SELECT * FROM "rows" WHERE id = 'x' LIMIT 1`, 0 },
			gorm.ErrRecordNotFound)
	})
	if out != "" {
		t.Errorf("a missing row was logged:\n%s", out)
	}
}

// The setting above silences one specific non-error, not error logging. A
// connection that dropped or a constraint that fired still has to reach
// whoever is on call.
func TestRealErrorsStillLog(t *testing.T) {
	out := captureLog(t, func() {
		newLogger().Trace(context.Background(), time.Now(),
			func() (string, int64) { return `SELECT 1`, 0 },
			errors.New("connection refused"))
	})
	if !strings.Contains(out, "connection refused") {
		t.Errorf("a real error was swallowed along with the not-found ones; log was:\n%s", out)
	}
}

// New pings before returning, so a database that is not there fails startup
// instead of the first request.
func TestNewFailsOnAnUnreachableDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := New(ctx, "postgres://nobody:nothing@127.0.0.1:1/nograph?sslmode=disable&connect_timeout=1")
	if err == nil {
		t.Fatal("New connected to a database that does not exist")
	}
	if !strings.Contains(err.Error(), "database") {
		t.Errorf("error = %q, want it to say the database is the problem", err)
	}
}
