package realtime

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// eventually fails the test unless cond holds within a few seconds. The
// server's side of a socket ends a moment after the client's, so what it
// records afterwards has to be waited for.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func open() float64 { return testutil.ToFloat64(metrics.WebSocketConnections) }

// settled waits for the sockets of earlier tests to finish closing. Their
// server side ends a moment after the test that opened them, and the gauge is
// shared, so a test reading it any sooner could see one of them go.
func settled(t *testing.T) {
	t.Helper()
	eventually(t, "earlier tests' sockets have closed", func() bool { return open() == 0 })
}

func disconnects(code websocket.StatusCode) prometheus.Counter {
	return metrics.WebSocketDisconnects.WithLabelValues(strconv.Itoa(int(code)))
}

func TestOpenSocketsAreCountedUntilTheyClose(t *testing.T) {
	settled(t)
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	closedBefore := testutil.ToFloat64(disconnects(websocket.StatusNormalClosure))

	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")
	if got := open(); got != 1 {
		t.Fatalf("with one socket open the gauge reads %v", got)
	}

	_ = ws.Close(websocket.StatusNormalClosure, "bye")
	eventually(t, "the gauge is back to 0", func() bool { return open() == 0 })
	eventually(t, "the close is counted as normal", func() bool {
		return testutil.ToFloat64(disconnects(websocket.StatusNormalClosure))-closedBefore == 1
	})
}

// The code a socket is counted under is the one the client was given.
func TestADisconnectIsCountedWithItsCloseCode(t *testing.T) {
	f := newFixture(t)
	f.srv.ReverifyEvery = 20 * time.Millisecond
	f.auth.Issue("ngp_alice")
	suspended := disconnects(CloseTokenSuspended)
	before := testutil.ToFloat64(suspended)

	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")
	f.auth.Suspend("ngp_alice")
	if got := closeCode(t, ws); got != CloseTokenSuspended {
		t.Fatalf("closed with %d, want %d", got, CloseTokenSuspended)
	}
	eventually(t, "the close is counted under its code", func() bool {
		return testutil.ToFloat64(suspended)-before == 1
	})
}

func TestASessionThatCannotOpenIsCountedAsClosed(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	f.srv.OnOpen = func(context.Context, *Conn) error { return errors.New("no room for you") }
	failed := disconnects(websocket.StatusInternalError)
	failedBefore := testutil.ToFloat64(failed)

	ws := f.dial(t, "ngp_alice")
	if got := closeCode(t, ws); got != websocket.StatusInternalError {
		t.Fatalf("closed with %d, want %d", got, websocket.StatusInternalError)
	}
	eventually(t, "the failed session is counted", func() bool { return testutil.ToFloat64(failed)-failedBefore == 1 })
	eventually(t, "the gauge is back to 0", func() bool { return open() == 0 })
}

// Remove is safe on a connection track never saw, and must not count it as
// closing: the gauge would drift below the sockets really open.
func TestRemoveCountsOnlyWhatTrackCounted(t *testing.T) {
	settled(t)
	hub := NewHub(nil, "unused")
	c := newConn(nil, authn.Identity{}, "")
	before := open()

	hub.Remove(c)
	if got := open() - before; got != 0 {
		t.Fatalf("removing an untracked connection moved the gauge by %v", got)
	}

	hub.track(c)
	hub.track(c)
	if got := open() - before; got != 1 {
		t.Fatalf("tracking one connection twice moved the gauge by %v, want 1", got)
	}
	hub.Remove(c)
	hub.Remove(c)
	if got := open() - before; got != 0 {
		t.Fatalf("after removing it the gauge is off by %v", got)
	}
}
