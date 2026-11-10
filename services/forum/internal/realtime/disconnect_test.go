package realtime

import (
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Disconnect is how a token event ends a socket without waiting for the
// re-verify, so it has to find every socket of the actor - subscribed to
// something or not - leave everyone else alone, and close with the same code
// the re-verify would have used.
func TestDisconnectClosesEverySocketOfTheActor(t *testing.T) {
	cases := []struct {
		name  string
		cause error
		want  websocket.StatusCode
	}{
		{"suspended or revoked", authn.ErrTokenSuspended, CloseTokenSuspended},
		{"deleted", authn.ErrInvalidToken, CloseInvalidToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The fixture re-verifies hourly, so only Disconnect can explain
			// a close.
			f := newFixture(t)
			alice := f.auth.Issue("ngp_alice")
			f.auth.Issue("ngp_bob")

			subscribed := f.dial(t, "ngp_alice")
			expect(t, subscribed, "ready")
			send(t, subscribed, map[string]string{"type": "subscribe", "topic": "room:1"})
			expect(t, subscribed, "subscribed")

			// A socket that follows no topic is still the actor's socket.
			idle := f.dial(t, "ngp_alice")
			expect(t, idle, "ready")

			bob := f.dial(t, "ngp_bob")
			expect(t, bob, "ready")

			if n := f.hub.Disconnect(alice.ID, tc.cause); n != 2 {
				t.Fatalf("Disconnect closed %d socket(s), want 2", n)
			}
			for name, ws := range map[string]*websocket.Conn{"subscribed": subscribed, "idle": idle} {
				if got := closeCode(t, ws); got != tc.want {
					t.Errorf("the %s socket closed with %d, want %d", name, got, tc.want)
				}
			}

			send(t, bob, map[string]string{"type": "ping", "ref": "still-here"})
			if pong := expect(t, bob, "pong"); pong["ref"] != "still-here" {
				t.Errorf("another actor's socket answered %v", pong)
			}

			// Closed sockets leave the index, so it cannot grow without
			// bound and a repeat of the event finds nothing to do.
			deadline := time.Now().Add(5 * time.Second)
			for f.hub.Disconnect(alice.ID, tc.cause) != 0 {
				if time.Now().After(deadline) {
					t.Fatal("closed sockets were never forgotten")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestDisconnectOfAnActorWithNoSocketsDoesNothing(t *testing.T) {
	f := newFixture(t)
	if n := f.hub.Disconnect(uuid.New(), authn.ErrTokenSuspended); n != 0 {
		t.Errorf("Disconnect closed %d socket(s) of an actor with none", n)
	}
}
