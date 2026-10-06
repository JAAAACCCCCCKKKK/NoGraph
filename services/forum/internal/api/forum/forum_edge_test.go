package forum_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Input that cannot be right is refused before it reaches the database, with
// a 400 rather than a 404 or a 500.
func TestMalformedInputIs400(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	threadID := e.thread("ngp_alice", "general", "Hello")
	thread := "/threads/" + threadID

	long := func(n int) string { return strings.Repeat("x", n) }

	cases := []struct {
		name, method, path, token string
		body                      any
	}{
		{"thread id not a uuid", "GET", "/threads/nope", "", nil},
		{"thread id not a uuid, posts", "GET", "/threads/nope/posts", "", nil},
		{"post id not a number", "PATCH", "/posts/nope", "ngp_alice", obj{"body": "x"}},
		{"post id zero", "DELETE", "/posts/0", "ngp_alice", nil},
		{"actor id not a uuid", "GET", "/profiles/nope", "", nil},
		{"after not a number", "GET", thread + "/posts?after=nope", "", nil},
		{"after negative", "GET", thread + "/posts?after=-1", "", nil},
		{"cursor not base64", "GET", "/boards/general/threads?cursor=!!!", "", nil},
		{"cursor not json", "GET", "/boards/general/threads?cursor=bm9wZQ", "", nil},

		{"thread without a title", "POST", "/boards/general/threads", "ngp_alice", obj{"title": " ", "body": "x"}},
		{"thread title too long", "POST", "/boards/general/threads", "ngp_alice", obj{"title": long(201), "body": "x"}},
		{"thread without a body", "POST", "/boards/general/threads", "ngp_alice", obj{"title": "x", "body": ""}},
		{"thread body too long", "POST", "/boards/general/threads", "ngp_alice", obj{"title": "x", "body": long(20001)}},
		{"thread with an unknown field", "POST", "/boards/general/threads", "ngp_alice", obj{"title": "x", "body": "x", "pinned": true}},
		{"thread body not json", "POST", "/boards/general/threads", "ngp_alice", "just a string"},

		{"reply without a body", "POST", thread + "/posts", "ngp_alice", obj{"body": "   "}},
		{"reply too long", "POST", thread + "/posts", "ngp_alice", obj{"body": long(20001)}},
		{"edit without a body", "PATCH", "/posts/1", "ngp_alice", obj{"body": ""}},
		{"edit not json", "PATCH", "/posts/1", "ngp_alice", "nope"},

		{"patch with nothing in it", "PATCH", thread, "ngp_alice", obj{}},
		{"patch to an empty title", "PATCH", thread, "ngp_alice", obj{"title": ""}},
		{"patch not json", "PATCH", thread, "ngp_alice", "nope"},

		{"board name empty", "POST", "/boards", "ngp_setup_mod", obj{"slug": "ok", "name": " "}},
		{"board name too long", "POST", "/boards", "ngp_setup_mod", obj{"slug": "ok", "name": long(81)}},
		{"board description too long", "POST", "/boards", "ngp_setup_mod", obj{"slug": "ok", "name": "ok", "description": long(2001)}},
		{"board slug with a leading hyphen", "POST", "/boards", "ngp_setup_mod", obj{"slug": "-ok", "name": "ok"}},
		{"board slug too long", "POST", "/boards", "ngp_setup_mod", obj{"slug": long(41), "name": "ok"}},
		{"board not json", "POST", "/boards", "ngp_setup_mod", "nope"},

		{"profile not json", "PUT", "/profiles/me", "ngp_alice", "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out struct{ Error string }
			if got := e.do(tc.method, tc.path, tc.token, tc.body, &out); got != http.StatusBadRequest {
				t.Fatalf("%s %s = %d, want 400", tc.method, tc.path, got)
			}
			if out.Error == "" {
				t.Error(`a 400 must carry an {"error": ...} body saying what was wrong`)
			}
		})
	}
}

// A title is measured in characters, not bytes: 200 characters of any script
// fit, and the limit means the same thing to everyone.
func TestLengthLimitsCountCharactersNotBytes(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")

	title := strings.Repeat("字", 200) // 600 bytes
	var out struct {
		Thread struct{ Title string }
	}
	e.must(http.StatusCreated, "POST", "/boards/general/threads", "ngp_alice", obj{"title": title, "body": "x"}, &out)
	if utf8.RuneCountInString(out.Thread.Title) != 200 {
		t.Errorf("stored title is %d characters, want 200", utf8.RuneCountInString(out.Thread.Title))
	}
}

func TestUnknownResourcesAre404(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	missing := uuid.NewString()

	cases := []struct {
		method, path, token string
		body                any
	}{
		{"GET", "/boards/nowhere", "", nil},
		{"GET", "/boards/nowhere/threads", "", nil},
		{"POST", "/boards/nowhere/threads", "ngp_alice", obj{"title": "x", "body": "x"}},
		{"GET", "/threads/" + missing, "", nil},
		{"GET", "/threads/" + missing + "/posts", "", nil},
		{"POST", "/threads/" + missing + "/posts", "ngp_alice", obj{"body": "x"}},
		{"PATCH", "/threads/" + missing, "ngp_alice", obj{"title": "x"}},
		{"DELETE", "/threads/" + missing, "ngp_alice", nil},
		{"PATCH", "/posts/999999", "ngp_alice", obj{"body": "x"}},
		{"DELETE", "/posts/999999", "ngp_alice", nil},
		{"GET", "/profiles/" + missing, "", nil},
	}
	for _, tc := range cases {
		if got := e.do(tc.method, tc.path, tc.token, tc.body, nil); got != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, got)
		}
	}
}

// A post in a deleted thread is gone with it, even though its own row is
// untouched.
func TestPostsOfADeletedThreadAreGone(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	threadID := e.thread("ngp_alice", "general", "Hello")

	var reply struct{ ID int64 }
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_alice", obj{"body": "reply"}, &reply)
	e.must(http.StatusNoContent, "DELETE", "/threads/"+threadID, "ngp_alice", nil, nil)

	post := fmt.Sprintf("/posts/%d", reply.ID)
	if got := e.do("PATCH", post, "ngp_alice", obj{"body": "x"}, nil); got != http.StatusNotFound {
		t.Errorf("editing a post in a deleted thread = %d, want 404", got)
	}
	if got := e.do("DELETE", post, "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("deleting a post in a deleted thread = %d, want 404", got)
	}
	if got := e.do("GET", "/threads/"+threadID+"/posts", "", nil, nil); got != http.StatusNotFound {
		t.Errorf("listing a deleted thread's posts = %d, want 404", got)
	}
	// And it no longer appears in its board.
	var listing struct{ Threads []any }
	e.must(http.StatusOK, "GET", "/boards/general/threads", "", nil, &listing)
	if len(listing.Threads) != 0 {
		t.Errorf("a deleted thread is still listed: %v", listing.Threads)
	}
}

// Locking freezes a thread for everyone but moderators, edits included.
func TestLockedThreadFreezesEdits(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	threadID := e.thread("ngp_alice", "general", "Hello")

	var reply struct{ ID int64 }
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_alice", obj{"body": "reply"}, &reply)
	e.must(http.StatusOK, "PATCH", "/threads/"+threadID, "ngp_setup_mod", obj{"locked": true}, nil)

	if got := e.do("PATCH", fmt.Sprintf("/posts/%d", reply.ID), "ngp_alice", obj{"body": "edited"}, nil); got != http.StatusForbidden {
		t.Errorf("editing a post in a locked thread = %d, want 403", got)
	}
	// Removing your own words is still allowed.
	e.must(http.StatusNoContent, "DELETE", fmt.Sprintf("/posts/%d", reply.ID), "ngp_alice", nil, nil)
}

// The thread row is locked while a reply is written, so concurrent replies
// each see the count the previous one left. Without that lock two replies
// read the same count and one increment is lost.
func TestConcurrentRepliesKeepTheCountExact(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	threadID := ""
	const repliers = 8
	for i := range repliers {
		e.auth.Issue(fmt.Sprint("ngp_user", i))
	}
	threadID = e.thread("ngp_user0", "general", "Busy")

	const each = 5
	var wg sync.WaitGroup
	for i := range repliers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				if got := e.do("POST", "/threads/"+threadID+"/posts", fmt.Sprint("ngp_user", i), obj{"body": "reply"}, nil); got != http.StatusCreated {
					t.Errorf("reply = %d, want 201", got)
				}
			}
		}()
	}
	wg.Wait()

	var thread struct {
		PostCount int `json:"post_count"`
	}
	e.must(http.StatusOK, "GET", "/threads/"+threadID, "", nil, &thread)
	if want := 1 + repliers*each; thread.PostCount != want {
		t.Errorf("post_count = %d after %d concurrent replies, want %d", thread.PostCount, repliers*each, want)
	}
}

// A reply racing a moderator's lock must land on one side of it or the
// other. Whatever the order, a reply accepted after the lock would be a
// reply to a closed thread.
func TestNoReplyLandsAfterALock(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	threadID := e.thread("ngp_alice", "general", "Hello")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		e.do("PATCH", "/threads/"+threadID, "ngp_setup_mod", obj{"locked": true}, nil)
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			e.do("POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "racing"}, nil)
		}
	}()
	wg.Wait()

	// The lock is in place now, so nothing more may be added - and the count
	// must match the posts that actually exist.
	if got := e.do("POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "late"}, nil); got != http.StatusForbidden {
		t.Fatalf("reply after the lock = %d, want 403", got)
	}
	var thread struct {
		PostCount int `json:"post_count"`
	}
	var page struct{ Posts []any }
	e.must(http.StatusOK, "GET", "/threads/"+threadID, "", nil, &thread)
	e.must(http.StatusOK, "GET", "/threads/"+threadID+"/posts?limit=100", "", nil, &page)
	if thread.PostCount != len(page.Posts) {
		t.Errorf("post_count = %d but %d posts exist", thread.PostCount, len(page.Posts))
	}
}

// ?limit= is clamped rather than trusted or rejected.
func TestPageSizeIsClamped(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	threadID := e.thread("ngp_alice", "general", "Hello")

	// 111 posts in all: more than the maximum page, written directly because
	// the per-actor rate limit rightly stops one caller posting this fast.
	posts := make([]models.Post, 110)
	for i := range posts {
		posts[i] = models.Post{ThreadID: uuid.MustParse(threadID), AuthorID: uuid.New(), Body: "bulk"}
	}
	if err := e.db.Create(&posts).Error; err != nil {
		t.Fatalf("seeding posts: %v", err)
	}

	for query, want := range map[string]int{
		"":            30,  // the default
		"?limit=5":    5,   // as asked
		"?limit=1000": 100, // the maximum, not a thousand
		"?limit=0":    30,  // nonsense falls back to the default
		"?limit=-3":   30,
		"?limit=many": 30,
	} {
		var page struct{ Posts []any }
		e.must(http.StatusOK, "GET", "/threads/"+threadID+"/posts"+query, "", nil, &page)
		if len(page.Posts) != want {
			t.Errorf("posts%s returned %d, want %d", query, len(page.Posts), want)
		}
	}
}

func TestNotificationTextIsBounded(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob") // no profile: the notification cannot name him
	threadID := e.thread("ngp_alice", "general", "Hello")

	body := strings.Repeat("长", 500)
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": body}, nil)

	var sent []*chatv1.NotifyRequest
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if sent = e.chat.notifications(); len(sent) > 0 {
			break
		}
	}
	if len(sent) != 1 {
		t.Fatalf("chat received %d notifications, want 1", len(sent))
	}
	n := sent[0].GetNotification()
	if n.GetTitle() != "Someone replied to Hello" {
		t.Errorf("title = %q, want the anonymous form for a replier with no profile", n.GetTitle())
	}
	// Cut on a character boundary, never mid-character, and marked as cut.
	if got := utf8.RuneCountInString(n.GetBody()); got != 140 || !utf8.ValidString(n.GetBody()) || !strings.HasSuffix(n.GetBody(), "…") {
		t.Errorf("body is %d characters (valid UTF-8: %v), want 140 ending in an ellipsis", got, utf8.ValidString(n.GetBody()))
	}
}

// With the database gone every route answers 500 with the same opaque body,
// and readiness - not liveness - reports it.
func TestDatabaseOutageIsA500ThatLeaksNothing(t *testing.T) {
	e := newEnvWithDB(t, brokenDB(t))
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_mod", models.PermModerate)
	id := uuid.NewString()

	cases := []struct {
		method, path, token string
		body                any
	}{
		{"GET", "/boards", "", nil},
		{"GET", "/boards/general", "", nil},
		{"GET", "/boards/general/threads", "", nil},
		{"GET", "/threads/" + id, "", nil},
		{"GET", "/threads/" + id + "/posts", "", nil},
		{"GET", "/profiles/" + id, "", nil},
		{"GET", "/profiles/me", "ngp_alice", nil},
		{"PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice"}},
		{"POST", "/boards", "ngp_mod", obj{"slug": "general", "name": "General"}},
		{"POST", "/boards/general/threads", "ngp_alice", obj{"title": "x", "body": "x"}},
		{"POST", "/threads/" + id + "/posts", "ngp_alice", obj{"body": "x"}},
		{"PATCH", "/threads/" + id, "ngp_alice", obj{"title": "x"}},
		{"DELETE", "/threads/" + id, "ngp_alice", nil},
		{"PATCH", "/posts/1", "ngp_alice", obj{"body": "x"}},
		{"DELETE", "/posts/1", "ngp_alice", nil},
	}
	for _, tc := range cases {
		var out struct{ Error string }
		if got := e.do(tc.method, tc.path, tc.token, tc.body, &out); got != http.StatusInternalServerError {
			t.Errorf("%s %s = %d, want 500", tc.method, tc.path, got)
			continue
		}
		if out.Error != "internal server error" {
			t.Errorf("%s %s body = %q; a 500 must not describe its cause", tc.method, tc.path, out.Error)
		}
	}

	if got := e.do("GET", "/healthz", "", nil, nil); got != http.StatusOK {
		t.Errorf("/healthz = %d during a database outage; liveness must not depend on it", got)
	}
	var ready struct {
		Checks map[string]string
	}
	if got := e.do("GET", "/readyz", "", nil, &ready); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d during a database outage, want 503", got)
	}
	if ready.Checks["database"] != "failed" || ready.Checks["redis"] != "ok" {
		t.Errorf("readiness checks = %v, want the database named as the failure", ready.Checks)
	}
}

// Authenticated routes carry a budget per actor on top of the per-IP one, so
// one token cannot flood the service however many addresses it comes from.
func TestWritesAreRateLimitedPerActor(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")

	limited := 0
	for range 30 {
		switch got := e.do("GET", "/profiles/me", "ngp_alice", nil, nil); got {
		case http.StatusNotFound:
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Fatalf("unexpected status %d", got)
		}
	}
	if limited == 0 {
		t.Fatal("30 immediate requests from one actor were all admitted; the per-actor budget is not applied")
	}
	// Another actor, same address, is unaffected.
	if got := e.do("GET", "/profiles/me", "ngp_bob", nil, nil); got != http.StatusNotFound {
		t.Errorf("a different actor = %d, want 404 (admitted); alice's budget leaked onto bob", got)
	}
}

func TestSocketSubscriptionRules(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.url, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer ngp_alice"}},
	})
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()

	write := func(frame obj) {
		b, _ := json.Marshal(frame)
		if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("writing: %v", err)
		}
	}
	// answer reads until the frame answering ref arrives.
	answer := func(ref string) obj {
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for the answer to %q: %v", ref, err)
			}
			var frame obj
			_ = json.Unmarshal(data, &frame)
			if frame["ref"] == ref {
				return frame
			}
		}
	}
	code := func(frame obj) any { return frame["data"].(obj)["code"] }

	for _, topic := range []string{"", "post:1", "board:", "board:Not_A_Slug", "thread:" + strings.ToUpper(uuid.NewString()), "room:x"} {
		write(obj{"type": "subscribe", "topic": topic, "ref": "bad"})
		if got := answer("bad"); got["type"] != "error" || code(got) != "bad_topic" {
			t.Errorf("subscribe to %q answered %v, want a bad_topic error", topic, got)
		}
	}
	write(obj{"type": "post.create", "ref": "nope"})
	if got := answer("nope"); code(got) != "unknown_type" {
		t.Errorf("an unknown frame type answered %v", got)
	}

	// The cap is per socket. Paced under the socket's own frame limit, since
	// the point here is the subscription count, not the rate.
	for i := range 50 {
		ref := fmt.Sprint("s", i)
		write(obj{"type": "subscribe", "topic": fmt.Sprint("board:b", i), "ref": ref})
		if got := answer(ref); got["type"] != "subscribed" {
			t.Fatalf("subscription %d answered %v", i, got)
		}
		time.Sleep(110 * time.Millisecond)
	}
	write(obj{"type": "subscribe", "topic": "board:one-too-many", "ref": "over"})
	if got := answer("over"); got["type"] != "error" || code(got) != "too_many_subscriptions" {
		t.Fatalf("the 51st subscription answered %v, want too_many_subscriptions", got)
	}

	// Unsubscribing frees a slot.
	time.Sleep(200 * time.Millisecond)
	write(obj{"type": "unsubscribe", "topic": "board:b0", "ref": "un"})
	if got := answer("un"); got["type"] != "unsubscribed" || got["topic"] != "board:b0" {
		t.Fatalf("unsubscribe answered %v", got)
	}
	write(obj{"type": "subscribe", "topic": "board:one-too-many", "ref": "again"})
	if got := answer("again"); got["type"] != "subscribed" {
		t.Errorf("subscribing after freeing a slot answered %v", got)
	}
}
