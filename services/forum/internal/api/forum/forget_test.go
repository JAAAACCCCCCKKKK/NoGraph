package forum_test

import (
	"context"
	"net/http"
	"testing"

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
