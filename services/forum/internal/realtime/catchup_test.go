package realtime

import (
	"testing"
	"time"

	"github.com/coder/websocket"
)

// ReverifyAll is how a replica catches up on token events it may have missed
// while it was not listening: every socket checks its token again, and only
// the ones auth now refuses close - each with the code a scheduled re-verify
// would have used.
func TestReverifyAllClosesOnlyTheSocketsAuthNowRefuses(t *testing.T) {
	// The fixture re-verifies hourly, so only ReverifyAll can explain a
	// close.
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	f.auth.Issue("ngp_bob")
	f.auth.Issue("ngp_carol")

	alice := f.dial(t, "ngp_alice")
	expect(t, alice, "ready")
	bob := f.dial(t, "ngp_bob")
	expect(t, bob, "ready")
	carol := f.dial(t, "ngp_carol")
	expect(t, carol, "ready")

	// Changed while nothing was listening for the events that announce it.
	f.auth.Suspend("ngp_alice")
	f.auth.Delete("ngp_bob")

	if n := f.hub.ReverifyAll(); n != 3 {
		t.Fatalf("ReverifyAll asked %d socket(s), want 3", n)
	}
	if got := closeCode(t, alice); got != CloseTokenSuspended {
		t.Errorf("the suspended token's socket closed with %d, want %d", got, CloseTokenSuspended)
	}
	if got := closeCode(t, bob); got != CloseInvalidToken {
		t.Errorf("the deleted token's socket closed with %d, want %d", got, CloseInvalidToken)
	}

	send(t, carol, map[string]string{"type": "ping", "ref": "still-here"})
	if pong := expect(t, carol, "pong"); pong["ref"] != "still-here" {
		t.Errorf("a token that is still good lost its socket: %v", pong)
	}
}

// An auth outage during a catch-up is not a revocation: it counts toward the
// same tolerance a scheduled re-verify has, and only exhausting it closes the
// socket, with "try again later".
func TestReverifyAllRidesOutAnAuthOutage(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	f.auth.SetDown(true)
	checked := f.auth.Verifies()
	for range maxReverifyFailures - 1 {
		f.hub.ReverifyAll()
		checked++
		awaitVerifies(t, f, checked)
	}

	send(t, ws, map[string]string{"type": "ping", "ref": "still-here"})
	if pong := expect(t, ws, "pong"); pong["ref"] != "still-here" {
		t.Fatalf("the socket did not survive %d failed checks: %v", maxReverifyFailures-1, pong)
	}

	f.hub.ReverifyAll()
	if got := closeCode(t, ws); got != websocket.StatusTryAgainLater {
		t.Errorf("after %d failed checks the socket closed with %d, want %d",
			maxReverifyFailures, got, websocket.StatusTryAgainLater)
	}
}

func TestReverifyAllWithNoSocketsAsksNobody(t *testing.T) {
	f := newFixture(t)
	if n := f.hub.ReverifyAll(); n != 0 {
		t.Errorf("ReverifyAll asked %d socket(s) on a replica with none", n)
	}
}

// awaitVerifies waits until auth has been asked to verify n times in all.
func awaitVerifies(t *testing.T, f *fixture, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.auth.Verifies() < n {
		if time.Now().After(deadline) {
			t.Fatalf("auth was asked %d time(s), want %d", f.auth.Verifies(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
