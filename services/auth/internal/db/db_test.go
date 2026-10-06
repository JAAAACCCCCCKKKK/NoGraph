package db

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// captureLog redirects the standard logger — which is where newLogger writes —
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

// TestARowThatIsNotThereIsNotLogged covers a log-hygiene property that is
// really a disclosure one.
//
// "No token has this hash" is the ordinary answer on /auth/verify, which is
// unauthenticated and public. Under GORM's default logger each of those misses
// is written at error level with its SQL — so anyone on the network can drive
// error-level log volume at will, and every line carries the token hash they
// asked about. That hash is the whole credential /auth/verify accepts: the
// endpoint takes no other authentication, so whoever can read the logs can
// replay one to learn a token's id, usable state and permissions.
//
// The Trace call below is exactly the one GORM makes after a First that
// matched nothing, hash and all.
func TestARowThatIsNotThereIsNotLogged(t *testing.T) {
	const hash = "0000000000000000000000000000000000000000000000000000000000000000"
	sql := `SELECT * FROM "api_tokens" WHERE token_hash = '` + hash + `' ORDER BY "api_tokens"."id" LIMIT 1`

	out := captureLog(t, func() {
		newLogger().Trace(t.Context(), time.Now(),
			func() (string, int64) { return sql, 0 },
			gorm.ErrRecordNotFound)
	})

	if out != "" {
		t.Errorf("a missing row was logged:\n%s", out)
	}
	if strings.Contains(out, hash) {
		t.Error("...and the log line carries the token hash, which is the whole credential verify accepts")
	}
}

// TestRealErrorsStillLog is the other half: the setting above silences one
// specific non-error, not error logging. A connection that dropped or a
// constraint that fired still has to reach whoever is on call.
func TestRealErrorsStillLog(t *testing.T) {
	out := captureLog(t, func() {
		newLogger().Trace(t.Context(), time.Now(),
			func() (string, int64) { return `SELECT 1`, 0 },
			errors.New("connection refused"))
	})

	if !strings.Contains(out, "connection refused") {
		t.Errorf("a real error was swallowed along with the not-found ones; log was:\n%s", out)
	}
}
