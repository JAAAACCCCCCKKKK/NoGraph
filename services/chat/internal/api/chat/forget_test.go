package chat_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// Forgetting a deleted token is leaving every room it was in - public and
// private, owned or not - except its direct rooms, whose membership is fixed.
// The people still in those rooms are told, and what was said stays.
func TestForgetActorTakesTheTokenOutOfItsRooms(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")

	// Alice owns a public room and a private one, and is a member of Bob's.
	ownedPublic := e.room("ngp_alice", "public")
	ownedPrivate := e.room("ngp_alice", "private")
	e.must(http.StatusNoContent, "POST", "/rooms/"+ownedPrivate+"/members", "ngp_alice", obj{"actor_id": bob.ID}, nil)
	joined := e.room("ngp_bob", "public")
	e.must(http.StatusOK, "POST", "/rooms/"+ownedPublic+"/join", "ngp_bob", nil, nil)
	e.must(http.StatusOK, "POST", "/rooms/"+joined+"/join", "ngp_alice", nil, nil)
	e.must(http.StatusCreated, "POST", "/rooms/"+joined+"/messages", "ngp_alice", obj{"body": "hello"}, nil)

	var dm struct{ ID string }
	e.must(http.StatusCreated, "POST", "/dms", "ngp_alice", obj{"actor_id": bob.ID}, &dm)

	// Bob's socket is in every one of those rooms.
	s := e.socket("ngp_bob")

	if err := e.chat.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Fatalf("ForgetActor: %v", err)
	}

	left := map[string]bool{}
	for range 3 {
		frame := s.expect("member.left")
		if got := data(frame)["actor_id"]; got != alice.ID.String() {
			t.Errorf("member.left names %v, want alice", got)
		}
		left[data(frame)["room_id"].(string)] = true
	}
	for _, room := range []string{ownedPublic, ownedPrivate, joined} {
		if !left[room] {
			t.Errorf("no member.left for room %s; got %v", room, left)
		}
	}

	members := func(room string) []string {
		var out struct {
			Members []struct {
				ActorID string `json:"actor_id"`
			}
		}
		e.must(http.StatusOK, "GET", "/rooms/"+room+"/members", "ngp_bob", nil, &out)
		ids := make([]string, 0, len(out.Members))
		for _, m := range out.Members {
			ids = append(ids, m.ActorID)
		}
		return ids
	}
	for _, room := range []string{ownedPublic, ownedPrivate, joined} {
		if got := members(room); len(got) != 1 || got[0] != bob.ID.String() {
			t.Errorf("members of %s = %v, want bob alone", room, got)
		}
	}
	if got := members(dm.ID); len(got) != 2 {
		t.Errorf("members of the direct room = %v, want both, unchanged", got)
	}

	var history struct{ Messages []struct{ Body string } }
	e.must(http.StatusOK, "GET", "/rooms/"+joined+"/messages", "ngp_bob", nil, &history)
	if len(history.Messages) != 1 || history.Messages[0].Body != "hello" {
		t.Errorf("messages after forgetting their author = %+v, want alice's message kept", history.Messages)
	}

	// Delivery is at least once: a repeat finds nothing and says nothing.
	if err := e.chat.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Errorf("forgetting the same token again: %v", err)
	}
	if err := e.chat.ForgetActor(context.Background(), uuid.New()); err != nil {
		t.Errorf("forgetting a token chat never saw: %v", err)
	}
	s.send(obj{"type": "ping", "ref": "after"})
	for {
		frame := s.next()
		if frame["type"] == "member.left" {
			t.Fatalf("a repeat announced %v again", frame)
		}
		if frame["type"] == "pong" {
			break
		}
	}
}

// A failure is returned, not swallowed: the worker retries on it.
func TestForgetActorReportsADatabaseFailure(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.chat.ForgetActor(ctx, uuid.New()); err == nil {
		t.Error("ForgetActor reported success on a cancelled context")
	}
}
