package forum_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Forgetting a deleted token removes its profile and so frees its display
// name, but leaves what it wrote in place: other people replied to it.
func TestForgetActorRemovesTheProfileAndKeepsThePosts(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice"}, nil)
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Bob"}, nil)
	threadID := e.thread("ngp_alice", "general", "Hello")
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "hi alice"}, nil)

	if err := e.forum.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Fatalf("ForgetActor: %v", err)
	}

	if got := e.do("GET", "/profiles/"+alice.ID.String(), "", nil, nil); got != http.StatusNotFound {
		t.Errorf("the deleted token's profile = %d, want 404", got)
	}

	var thread struct {
		PostCount int `json:"post_count"`
		Author    struct {
			ID          string
			DisplayName *string `json:"display_name"`
		}
	}
	e.must(http.StatusOK, "GET", "/threads/"+threadID, "", nil, &thread)
	if thread.PostCount != 2 {
		t.Errorf("post_count = %d, want 2: forgetting the author must not remove the thread's posts", thread.PostCount)
	}
	if thread.Author.ID != alice.ID.String() || thread.Author.DisplayName != nil {
		t.Errorf("thread author = %+v, want alice's id with no name", thread.Author)
	}

	// Someone else's profile is untouched, and the name is free again.
	e.must(http.StatusOK, "GET", "/profiles/me", "ngp_bob", nil, nil)
	e.auth.Issue("ngp_carol")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_carol", obj{"display_name": "alice"}, nil)

	// Delivery is at least once, so a repeat must be harmless.
	if err := e.forum.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Errorf("forgetting the same token again: %v", err)
	}
	if err := e.forum.ForgetActor(context.Background(), uuid.New()); err != nil {
		t.Errorf("forgetting a token the forum never saw: %v", err)
	}
}

// A failure is returned, not swallowed: the worker retries on it.
func TestForgetActorReportsADatabaseFailure(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.forum.ForgetActor(ctx, uuid.New()); err == nil {
		t.Error("ForgetActor reported success on a cancelled context")
	}
}

// The gap forgetting must not leave: a request verified while its token was
// good that reaches the database only after the forum forgot the token. The
// fake auth still vouches for the token here, which is exactly the position
// such a request is in.
func TestAForgottenActorCannotWriteAProfileAfterwards(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")

	if err := e.forum.ForgetActor(context.Background(), alice.ID); err != nil {
		t.Fatalf("ForgetActor: %v", err)
	}

	if got := e.do("PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice"}, nil); got != http.StatusUnauthorized {
		t.Errorf("a forgotten actor writing a profile = %d, want 401", got)
	}
	if got := e.do("GET", "/profiles/"+alice.ID.String(), "", nil, nil); got != http.StatusNotFound {
		t.Errorf("the forgotten actor's profile = %d, want 404: the refused write must leave nothing", got)
	}
	// Nobody else is affected, and the name the refused write wanted is free.
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Alice"}, nil)
}

// A write already in flight when the token is forgotten holds the actor's
// lock, so forgetting waits for it - and then removes what it wrote.
func TestForgettingWaitsForAProfileWriteInFlight(t *testing.T) {
	e := newEnv(t)
	alice := uuid.New()

	tx := e.db.Begin()
	t.Cleanup(func() { tx.Rollback() })
	if err := tx.Exec(`INSERT INTO profiles (actor_id, display_name) VALUES (?, 'Alice')`, alice).Error; err != nil {
		t.Fatalf("writing the profile: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- e.forum.ForgetActor(context.Background(), alice) }()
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
	if n := countProfiles(t, e, alice); n != 0 {
		t.Errorf("%d profile(s) left for the forgotten actor, want 0", n)
	}
}

// And the other way round: forgetting already in flight holds the lock, so
// the write waits for it, then sees that the actor is forgotten.
func TestAProfileWriteWaitsForForgettingInFlight(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")

	tx := e.db.Begin()
	t.Cleanup(func() { tx.Rollback() })
	if err := tx.Exec(`SELECT lock_actor(?)`, alice.ID).Error; err != nil {
		t.Fatalf("locking the actor: %v", err)
	}
	if err := tx.Exec(`INSERT INTO forgotten_actors (actor_id) VALUES (?)`, alice.ID).Error; err != nil {
		t.Fatalf("recording the actor: %v", err)
	}

	status := make(chan int, 1)
	go func() { status <- rawRequest("PUT", e.url+"/profiles/me", "ngp_alice", `{"display_name":"Alice"}`) }()
	select {
	case got := <-status:
		t.Fatalf("the write was answered (%d) while forgetting was still open", got)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit().Error; err != nil {
		t.Fatalf("committing: %v", err)
	}
	select {
	case got := <-status:
		if got != http.StatusUnauthorized {
			t.Errorf("the write that waited = %d, want 401", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write never finished after forgetting committed")
	}
	if n := countProfiles(t, e, alice.ID); n != 0 {
		t.Errorf("%d profile(s) written for a forgotten actor, want 0", n)
	}
}

func countProfiles(t *testing.T, e *env, actor uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := e.db.Table("profiles").Where("actor_id = ?", actor).Count(&n).Error; err != nil {
		t.Fatalf("counting profiles: %v", err)
	}
	return n
}

// rawRequest sends one request and returns its status, or 0 if it could not
// be sent. Unlike env.do it is safe off the test goroutine: it never fails the
// test itself.
func rawRequest(method, url, token, body string) int {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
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
