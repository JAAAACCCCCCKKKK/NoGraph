package chat_test

import (
	"context"
	"net/http"
	"testing"
	"time"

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

// After forgetting, no new membership can be made for the actor by any path:
// not by its own requests still in flight - the fake auth still vouches for
// the token, which is the position such a request is in - and not by anyone
// naming it later.
func TestAForgottenActorCannotBeGivenAMembershipAfterwards(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	carol := e.auth.Issue("ngp_carol")

	public := e.room("ngp_bob", "public")
	private := e.room("ngp_bob", "private")

	if err := e.chat.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Fatalf("ForgetActor: %v", err)
	}

	// Its own requests: the answer auth would now give.
	for _, tc := range []struct {
		name, method, path string
		body               any
	}{
		{"joining a public room", "POST", "/rooms/" + public + "/join", nil},
		{"creating a room", "POST", "/rooms", obj{"name": "late"}},
		{"opening a direct room", "POST", "/dms", obj{"actor_id": carol.ID}},
	} {
		if got := e.do(tc.method, tc.path, "ngp_alice", tc.body, nil); got != http.StatusUnauthorized {
			t.Errorf("%s as the forgotten actor = %d, want 401", tc.name, got)
		}
	}

	// Someone else naming it: it no longer exists.
	if got := e.do("POST", "/rooms/"+private+"/members", "ngp_bob", obj{"actor_id": alice.ID}, nil); got != http.StatusBadRequest {
		t.Errorf("adding the forgotten actor to a private room = %d, want 400", got)
	}
	if got := e.do("POST", "/dms", "ngp_bob", obj{"actor_id": alice.ID}, nil); got != http.StatusBadRequest {
		t.Errorf("opening a direct room with the forgotten actor = %d, want 400", got)
	}

	// Each refusal rolled back whole: no membership, and no room left
	// behind without one.
	var memberships, rooms int64
	if err := e.db.Table("room_members").Where("actor_id = ?", alice.ID).Count(&memberships).Error; err != nil {
		t.Fatalf("counting memberships: %v", err)
	}
	if err := e.db.Table("rooms").Where("created_by = ? OR dm_key LIKE ?", alice.ID, "%"+alice.ID.String()+"%").Count(&rooms).Error; err != nil {
		t.Fatalf("counting rooms: %v", err)
	}
	if memberships != 0 || rooms != 0 {
		t.Errorf("after the refusals: %d membership(s) and %d room(s) for the forgotten actor, want none", memberships, rooms)
	}

	// Everyone else carries on.
	e.must(http.StatusOK, "POST", "/rooms/"+public+"/join", "ngp_carol", nil, nil)
}

// A membership already being written when the token is forgotten holds the
// actor's lock, so forgetting waits for it - and then removes it.
func TestForgettingWaitsForAMembershipWriteInFlight(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_bob")
	alice := uuid.New()
	room := e.room("ngp_bob", "public")

	tx := e.db.Begin()
	t.Cleanup(func() { tx.Rollback() })
	if err := tx.Exec(`INSERT INTO room_members (room_id, actor_id) VALUES (?, ?)`, room, alice).Error; err != nil {
		t.Fatalf("writing the membership: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- e.chat.ForgetActor(context.Background(), alice) }()
	select {
	case err := <-done:
		t.Fatalf("ForgetActor returned (%v) while a write for the actor was still open", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit().Error; err != nil {
		t.Fatalf("committing the write: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ForgetActor: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ForgetActor never finished after the write committed")
	}
	if n := countMemberships(t, e, alice); n != 0 {
		t.Errorf("%d membership(s) left for the forgotten actor, want 0", n)
	}
}

// And the other way round: forgetting already in flight holds the lock, so a
// join waits for it, then sees that the actor is forgotten.
func TestAJoinWaitsForForgettingInFlight(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	room := e.room("ngp_bob", "public")

	tx := e.db.Begin()
	t.Cleanup(func() { tx.Rollback() })
	if err := tx.Exec(`SELECT lock_actor(?)`, alice.ID).Error; err != nil {
		t.Fatalf("locking the actor: %v", err)
	}
	if err := tx.Exec(`INSERT INTO forgotten_actors (actor_id) VALUES (?)`, alice.ID).Error; err != nil {
		t.Fatalf("recording the actor: %v", err)
	}

	status := make(chan int, 1)
	go func() { status <- rawRequest("POST", e.url+"/rooms/"+room+"/join", "ngp_alice") }()
	select {
	case got := <-status:
		t.Fatalf("the join was answered (%d) while forgetting was still open", got)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit().Error; err != nil {
		t.Fatalf("committing: %v", err)
	}
	select {
	case got := <-status:
		if got != http.StatusUnauthorized {
			t.Errorf("the join that waited = %d, want 401", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the join never finished after forgetting committed")
	}
	if n := countMemberships(t, e, alice.ID); n != 0 {
		t.Errorf("%d membership(s) written for a forgotten actor, want 0", n)
	}
}

func countMemberships(t *testing.T, e *env, actor uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := e.db.Table("room_members").Where("actor_id = ?", actor).Count(&n).Error; err != nil {
		t.Fatalf("counting memberships: %v", err)
	}
	return n
}

// rawRequest sends one bodiless request and returns its status, or 0 if it
// could not be sent. Unlike env.do it is safe off the test goroutine: it never
// fails the test itself.
func rawRequest(method, url, token string) int {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
