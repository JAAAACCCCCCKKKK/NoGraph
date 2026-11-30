package forum_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/forum"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn/authntest"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/outbox"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// stubChat is the chat service as the forum sees it. It records notifications
// and answers presence from a set.
type stubChat struct {
	mu       sync.Mutex
	notified []*chatv1.NotifyRequest
	online   map[string]bool
	down     bool
}

func (s *stubChat) Notify(_ context.Context, req *chatv1.NotifyRequest, _ ...grpc.CallOption) (*chatv1.NotifyResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, status.Error(codes.Unavailable, "chat is down")
	}
	s.notified = append(s.notified, req)
	return &chatv1.NotifyResponse{}, nil
}

func (s *stubChat) GetPresence(_ context.Context, req *chatv1.GetPresenceRequest, _ ...grpc.CallOption) (*chatv1.GetPresenceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, status.Error(codes.Unavailable, "chat is down")
	}
	var online []string
	for _, id := range req.GetActorIds() {
		if s.online[id] {
			online = append(online, id)
		}
	}
	return &chatv1.GetPresenceResponse{OnlineActorIds: online}, nil
}

func (s *stubChat) notifications() []*chatv1.NotifyRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*chatv1.NotifyRequest(nil), s.notified...)
}

// env is the whole service on a real listener: real router, real Postgres,
// real hub over an in-memory Redis, with auth and chat faked at the gRPC
// client boundary.
type env struct {
	t *testing.T
	// db is the connection the service is using, for tests that need to
	// arrange rows the API would not let one caller write.
	db   *gorm.DB
	auth *authntest.Fake
	chat *stubChat
	url  string
	// forum is the service's handler, for what is driven by something other
	// than a request - a token event.
	forum *forum.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWithDB(t, testdb.New(t))
}

// newEnvWithDB is newEnv over a database connection the test supplies, which
// is how a test puts the service in front of a database that is down.
func newEnvWithDB(t *testing.T, db *gorm.DB) *env {
	t.Helper()
	return newEnvWithOutbox(t, db, nil)
}

// newEnvWithOutbox is the service as it runs with a broker configured:
// notifications go through ob rather than chat's Notify RPC.
func newEnvWithOutbox(t *testing.T, db *gorm.DB, ob *outbox.Outbox) *env {
	t.Helper()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := realtime.NewHub(rdb, "test:forum:events")
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("starting hub: %v", err)
	}

	e := &env{t: t, db: db, auth: authntest.New(), chat: &stubChat{online: map[string]bool{}}}
	handler, forumH := api.NewRouter(&api.Server{
		DB: db, Redis: rdb, Hub: hub, Verifier: e.auth, Chat: e.chat, Outbox: ob,
		// High enough that no test trips the limiter by accident.
		Cfg: &config.Config{RateLimitRPS: 1000, RateLimitBurst: 1000, WSReverifyInterval: time.Hour},
	})
	e.forum = forumH
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	e.url = ts.URL
	return e
}

// do sends a request and decodes the JSON response into out, when given.
func (e *env) do(method, path, token string, body, out any) int {
	e.t.Helper()

	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("encoding body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequest(method, e.url+path, reader)
	if err != nil {
		e.t.Fatalf("building request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatalf("%s %s: decoding %d response: %v", method, path, resp.StatusCode, err)
		}
	}
	return resp.StatusCode
}

// must is do for the calls a test depends on rather than asserts about.
func (e *env) must(want int, method, path, token string, body, out any) {
	e.t.Helper()
	if got := e.do(method, path, token, body, out); got != want {
		e.t.Fatalf("%s %s = %d, want %d", method, path, got, want)
	}
}

type obj = map[string]any

// board creates a board as a freshly issued moderator.
func (e *env) board(slug string) {
	e.t.Helper()
	e.auth.Issue("ngp_setup_mod", models.PermModerate)
	e.must(http.StatusCreated, "POST", "/boards", "ngp_setup_mod", obj{"slug": slug, "name": strings.ToUpper(slug)}, nil)
}

// thread opens a thread and returns its id.
func (e *env) thread(token, slug, title string) string {
	e.t.Helper()
	var out struct {
		Thread struct{ ID string }
	}
	e.must(http.StatusCreated, "POST", "/boards/"+slug+"/threads", token, obj{"title": title, "body": "first"}, &out)
	return out.Thread.ID
}

func TestWritesNeedAUsableToken(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_held")
	e.auth.Suspend("ngp_held")
	e.auth.Issue("ngp_ok")

	body := obj{"title": "hello", "body": "world"}
	if got := e.do("POST", "/boards/general/threads", "", body, nil); got != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", got)
	}
	if got := e.do("POST", "/boards/general/threads", "ngp_nobody", body, nil); got != http.StatusUnauthorized {
		t.Errorf("unknown token = %d, want 401", got)
	}
	if got := e.do("POST", "/boards/general/threads", "ngp_held", body, nil); got != http.StatusForbidden {
		t.Errorf("suspended token = %d, want 403", got)
	}

	// An outage must read as an outage, never as "you are not signed in".
	e.auth.SetDown(true)
	if got := e.do("POST", "/boards/general/threads", "ngp_ok", body, nil); got != http.StatusServiceUnavailable {
		t.Errorf("auth down = %d, want 503", got)
	}
	// Reads are public and do not involve auth at all, so they keep working.
	if got := e.do("GET", "/boards/general/threads", "", nil, nil); got != http.StatusOK {
		t.Errorf("public read during an auth outage = %d, want 200", got)
	}
}

func TestOnlyModeratorsCreateBoards(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_user")
	e.auth.Issue("ngp_mod", models.PermModerate)

	req := obj{"slug": "general", "name": "General"}
	if got := e.do("POST", "/boards", "ngp_user", req, nil); got != http.StatusForbidden {
		t.Fatalf("ordinary token = %d, want 403", got)
	}
	e.must(http.StatusCreated, "POST", "/boards", "ngp_mod", req, nil)
	if got := e.do("POST", "/boards", "ngp_mod", req, nil); got != http.StatusConflict {
		t.Errorf("duplicate slug = %d, want 409", got)
	}
	if got := e.do("POST", "/boards", "ngp_mod", obj{"slug": "Not A Slug", "name": "x"}, nil); got != http.StatusBadRequest {
		t.Errorf("bad slug = %d, want 400", got)
	}

	var list struct{ Boards []struct{ Slug string } }
	e.must(http.StatusOK, "GET", "/boards", "", nil, &list)
	if len(list.Boards) != 1 || list.Boards[0].Slug != "general" {
		t.Errorf("boards = %+v", list.Boards)
	}
}

func TestThreadAndPostLifecycle(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice"}, nil)

	threadID := e.thread("ngp_alice", "general", "Hello")

	// Bob replies; the thread's counters move with the post.
	var reply struct {
		ID     int64
		Author struct {
			ID          string
			DisplayName *string `json:"display_name"`
		}
	}
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "hi alice"}, &reply)
	if reply.Author.DisplayName != nil {
		t.Errorf("bob has no profile, so his name must be null, got %q", *reply.Author.DisplayName)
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
		t.Errorf("post_count = %d, want 2", thread.PostCount)
	}
	if thread.Author.ID != alice.ID.String() || thread.Author.DisplayName == nil || *thread.Author.DisplayName != "Alice" {
		t.Errorf("thread author = %+v, want Alice", thread.Author)
	}

	// Only the author edits a post - not another user, and not a moderator.
	post := fmt.Sprintf("/posts/%d", reply.ID)
	if got := e.do("PATCH", post, "ngp_alice", obj{"body": "edited by alice"}, nil); got != http.StatusForbidden {
		t.Errorf("editing someone else's post = %d, want 403", got)
	}
	if got := e.do("PATCH", post, "ngp_setup_mod", obj{"body": "edited by mod"}, nil); got != http.StatusForbidden {
		t.Errorf("a moderator editing a post = %d, want 403", got)
	}
	var edited struct {
		Body     string
		EditedAt *time.Time `json:"edited_at"`
	}
	e.must(http.StatusOK, "PATCH", post, "ngp_bob", obj{"body": "hi alice!"}, &edited)
	if edited.Body != "hi alice!" || edited.EditedAt == nil {
		t.Errorf("edited post = %+v", edited)
	}

	// A deleted post leaves a placeholder, not a hole and not its text.
	if got := e.do("DELETE", post, "ngp_alice", nil, nil); got != http.StatusForbidden {
		t.Errorf("deleting someone else's post = %d, want 403", got)
	}
	e.must(http.StatusNoContent, "DELETE", post, "ngp_setup_mod", nil, nil)

	var page struct {
		Posts []struct {
			ID      int64
			Body    string
			Deleted bool
		}
	}
	e.must(http.StatusOK, "GET", "/threads/"+threadID+"/posts", "", nil, &page)
	if len(page.Posts) != 2 || !page.Posts[1].Deleted || page.Posts[1].Body != "" {
		t.Errorf("posts after delete = %+v; want the second kept as an empty placeholder", page.Posts)
	}
	if got := e.do("PATCH", post, "ngp_bob", obj{"body": "back"}, nil); got != http.StatusNotFound {
		t.Errorf("editing a deleted post = %d, want 404", got)
	}

	// Deleting the thread hides it everywhere.
	if got := e.do("DELETE", "/threads/"+threadID, "ngp_bob", nil, nil); got != http.StatusForbidden {
		t.Errorf("deleting someone else's thread = %d, want 403", got)
	}
	e.must(http.StatusNoContent, "DELETE", "/threads/"+threadID, "ngp_alice", nil, nil)
	if got := e.do("GET", "/threads/"+threadID, "", nil, nil); got != http.StatusNotFound {
		t.Errorf("a deleted thread = %d, want 404", got)
	}
	if got := e.do("POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "late"}, nil); got != http.StatusNotFound {
		t.Errorf("replying to a deleted thread = %d, want 404", got)
	}
}

func TestLockingIsModeratorOnlyAndStopsReplies(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	threadID := e.thread("ngp_alice", "general", "Hello")
	path := "/threads/" + threadID

	// The author may retitle, but locking is not theirs to do.
	e.must(http.StatusOK, "PATCH", path, "ngp_alice", obj{"title": "Hello again"}, nil)
	if got := e.do("PATCH", path, "ngp_alice", obj{"locked": true}, nil); got != http.StatusForbidden {
		t.Fatalf("author locking their own thread = %d, want 403", got)
	}
	if got := e.do("PATCH", path, "ngp_bob", obj{"title": "mine now"}, nil); got != http.StatusForbidden {
		t.Errorf("retitling someone else's thread = %d, want 403", got)
	}

	e.must(http.StatusOK, "PATCH", path, "ngp_setup_mod", obj{"locked": true}, nil)
	if got := e.do("POST", path+"/posts", "ngp_bob", obj{"body": "too late"}, nil); got != http.StatusForbidden {
		t.Errorf("replying to a locked thread = %d, want 403", got)
	}
	// A moderator can still post, e.g. to say why it was locked.
	e.must(http.StatusCreated, "POST", path+"/posts", "ngp_setup_mod", obj{"body": "locked: off topic"}, nil)

	// "locked": false must unlock; an absent field must not.
	e.must(http.StatusOK, "PATCH", path, "ngp_setup_mod", obj{"pinned": true}, nil)
	if got := e.do("POST", path+"/posts", "ngp_bob", obj{"body": "still locked?"}, nil); got != http.StatusForbidden {
		t.Errorf("a patch that did not mention locked unlocked the thread (%d)", got)
	}
	e.must(http.StatusOK, "PATCH", path, "ngp_setup_mod", obj{"locked": false}, nil)
	e.must(http.StatusCreated, "POST", path+"/posts", "ngp_bob", obj{"body": "thanks"}, nil)
}

func TestThreadListingOrderAndPagination(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")

	ids := map[string]string{}
	for _, title := range []string{"a", "b", "c", "d", "e"} {
		ids[title] = e.thread("ngp_alice", "general", title)
	}
	// Bump "b" with a reply and pin "a": expected order a, b, e, d, c.
	e.must(http.StatusCreated, "POST", "/threads/"+ids["b"]+"/posts", "ngp_alice", obj{"body": "bump"}, nil)
	e.must(http.StatusOK, "PATCH", "/threads/"+ids["a"], "ngp_setup_mod", obj{"pinned": true}, nil)

	var titles []string
	path := "/boards/general/threads?limit=2"
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
		var page struct {
			Threads    []struct{ Title string }
			NextCursor *string `json:"next_cursor"`
		}
		e.must(http.StatusOK, "GET", path, "", nil, &page)
		for _, th := range page.Threads {
			titles = append(titles, th.Title)
		}
		if page.NextCursor == nil {
			break
		}
		path = "/boards/general/threads?limit=2&cursor=" + *page.NextCursor
	}

	if got, want := strings.Join(titles, ""), "abedc"; got != want {
		t.Errorf("listing order = %q, want %q (pinned, then most recently active; no repeats, none skipped)", got, want)
	}
	if got := e.do("GET", "/boards/general/threads?cursor=garbage", "", nil, nil); got != http.StatusBadRequest {
		t.Errorf("garbage cursor = %d, want 400", got)
	}
}

func TestPostPagination(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	threadID := e.thread("ngp_alice", "general", "Hello")
	for i := range 4 {
		e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_alice", obj{"body": fmt.Sprint("reply ", i)}, nil)
	}

	var bodies []string
	path := "/threads/" + threadID + "/posts?limit=2"
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
		var page struct {
			Posts     []struct{ Body string }
			NextAfter *int64 `json:"next_after"`
		}
		e.must(http.StatusOK, "GET", path, "", nil, &page)
		for _, p := range page.Posts {
			bodies = append(bodies, p.Body)
		}
		if page.NextAfter == nil {
			break
		}
		path = fmt.Sprintf("/threads/%s/posts?limit=2&after=%d", threadID, *page.NextAfter)
	}
	if got, want := strings.Join(bodies, "|"), "first|reply 0|reply 1|reply 2|reply 3"; got != want {
		t.Errorf("posts = %q, want %q", got, want)
	}
}

func TestProfiles(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")

	if got := e.do("GET", "/profiles/me", "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("profile before it exists = %d, want 404", got)
	}
	for _, bad := range []string{"", "x", " ", "two  spaces", "-lead", "trail.", strings.Repeat("a", 41), "<script>"} {
		if got := e.do("PUT", "/profiles/me", "ngp_alice", obj{"display_name": bad}, nil); got != http.StatusBadRequest {
			t.Errorf("display_name %q = %d, want 400", bad, got)
		}
	}

	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice"}, nil)
	// Case-insensitively unique, so nobody can pass as someone else.
	if got := e.do("PUT", "/profiles/me", "ngp_bob", obj{"display_name": "aLiCe"}, nil); got != http.StatusConflict {
		t.Errorf("taking a name that differs only in case = %d, want 409", got)
	}
	// Renaming replaces rather than adding a second profile, and frees the old name.
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_alice", obj{"display_name": "Alice Liddell"}, nil)
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Alice"}, nil)

	path := "/profiles/" + alice.ID.String()
	var profile struct {
		DisplayName string `json:"display_name"`
		Online      *bool
	}

	e.must(http.StatusOK, "GET", path, "", nil, &profile)
	if profile.DisplayName != "Alice Liddell" || profile.Online == nil || *profile.Online {
		t.Errorf("profile = %+v, want Alice Liddell, offline", profile)
	}

	e.chat.online[alice.ID.String()] = true
	e.must(http.StatusOK, "GET", path, "", nil, &profile)
	if profile.Online == nil || !*profile.Online {
		t.Errorf("online = %v, want true once chat reports a socket", profile.Online)
	}

	// Presence decorates the profile; chat being down must not fail it.
	e.chat.down = true
	profile.Online = nil
	e.must(http.StatusOK, "GET", path, "", nil, &profile)
	if profile.Online != nil {
		t.Errorf("online = %v, want null (unknown) while chat is down", *profile.Online)
	}
}

func TestReplyNotifiesTheThreadAuthorThroughChat(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.must(http.StatusOK, "PUT", "/profiles/me", "ngp_bob", obj{"display_name": "Bob"}, nil)
	threadID := e.thread("ngp_alice", "general", "Hello")

	// Replying to your own thread notifies nobody.
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_alice", obj{"body": "bump"}, nil)
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "hi alice"}, nil)

	// The notification is sent after the response, so wait for it.
	var sent []*chatv1.NotifyRequest
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if sent = e.chat.notifications(); len(sent) > 0 {
			break
		}
	}
	if len(sent) != 1 {
		t.Fatalf("chat received %d notifications, want exactly 1 (for bob's reply only)", len(sent))
	}
	n := sent[0]
	if len(n.GetActorIds()) != 1 || n.GetActorIds()[0] != alice.ID.String() {
		t.Errorf("recipients = %v, want the thread author %s", n.GetActorIds(), alice.ID)
	}
	if got := n.GetNotification(); got.GetKind() != "forum.reply" || got.GetTitle() != "Bob replied to Hello" ||
		got.GetBody() != "hi alice" || got.GetLink() != "/threads/"+threadID {
		t.Errorf("notification = %+v", got)
	}

	// Chat being down costs the replier nothing.
	e.chat.down = true
	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "again"}, nil)
}

func TestSocketDeliversForumEvents(t *testing.T) {
	e := newEnv(t)
	e.board("general")
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	threadID := e.thread("ngp_alice", "general", "Hello")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
			t.Fatalf("writing frame: %v", err)
		}
	}
	// next reads until a frame of the wanted type arrives.
	next := func(frameType string) obj {
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %q: %v", frameType, err)
			}
			var frame obj
			_ = json.Unmarshal(data, &frame)
			if frame["type"] == frameType {
				return frame
			}
		}
	}

	next("ready")
	write(obj{"type": "subscribe", "topic": "thread:" + threadID})
	next("subscribed")
	write(obj{"type": "subscribe", "topic": "board:general"})
	next("subscribed")
	write(obj{"type": "subscribe", "topic": "thread:not-a-uuid", "ref": "bad"})
	if frame := next("error"); frame["ref"] != "bad" || frame["data"].(obj)["code"] != "bad_topic" {
		t.Errorf("bad topic answered with %v", frame)
	}

	e.must(http.StatusCreated, "POST", "/threads/"+threadID+"/posts", "ngp_bob", obj{"body": "live reply"}, nil)

	created := next("post.created")
	if created["topic"] != "thread:"+threadID || created["data"].(obj)["body"] != "live reply" {
		t.Errorf("post.created = %v", created)
	}
	// The same reply bumps the thread in the board listing.
	bumped := next("thread.updated")
	if bumped["topic"] != "board:general" || bumped["data"].(obj)["post_count"] != float64(2) {
		t.Errorf("thread.updated = %v", bumped)
	}

	e.must(http.StatusNoContent, "DELETE", "/threads/"+threadID, "ngp_alice", nil, nil)
	if gone := next("thread.deleted"); gone["data"].(obj)["id"] != threadID {
		t.Errorf("thread.deleted = %v", gone)
	}
}

// brokenDB returns a connection to the test database whose pool has been
// closed, so every query fails the way it would with Postgres gone.
func brokenDB(t *testing.T) *gorm.DB {
	t.Helper()
	testdb.New(t) // skips without a test database, and loads its DSN

	db, err := gorm.Open(postgres.Open(os.Getenv(testdb.EnvVar)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("accessing pool: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("closing pool: %v", err)
	}
	return db
}
