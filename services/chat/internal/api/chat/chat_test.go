package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/chat"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn/authntest"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/chat/v1"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/rpc"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// stubForum is the forum service as chat sees it.
type stubForum struct {
	mu      sync.Mutex
	threads map[string]bool
	names   map[string]string
	down    bool
}

func (s *stubForum) GetThread(_ context.Context, req *forumv1.GetThreadRequest, _ ...grpc.CallOption) (*forumv1.GetThreadResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, status.Error(codes.Unavailable, "forum is down")
	}
	if !s.threads[req.GetId()] {
		return nil, status.Error(codes.NotFound, "thread not found")
	}
	return &forumv1.GetThreadResponse{Thread: &forumv1.Thread{Id: req.GetId()}}, nil
}

func (s *stubForum) GetProfiles(_ context.Context, req *forumv1.GetProfilesRequest, _ ...grpc.CallOption) (*forumv1.GetProfilesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, status.Error(codes.Unavailable, "forum is down")
	}
	resp := &forumv1.GetProfilesResponse{}
	for _, id := range req.GetActorIds() {
		if name, ok := s.names[id]; ok {
			resp.Profiles = append(resp.Profiles, &forumv1.Profile{ActorId: id, DisplayName: name})
		}
	}
	return resp, nil
}

func (s *stubForum) setDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// env is the whole service on a real listener: real router, real Postgres,
// real hub and presence over an in-memory Redis, and the real gRPC server on
// an in-memory listener. Auth and forum are faked at the client boundary.
type env struct {
	t *testing.T
	// db is the connection the service is using, for tests that need to
	// arrange rows the API would not let one caller write.
	db    *gorm.DB
	auth  *authntest.Fake
	forum *stubForum
	url   string
	// peer is a client of this service's own ChatService, as the forum
	// would hold one.
	peer chatv1.ChatServiceClient
	// chat is the service's handler, for what is driven by something other
	// than a request - a token event.
	chat *chat.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWithDB(t, testdb.New(t))
}

// newEnvWithDB is newEnv over a database connection the test supplies, which
// is how a test puts the service in front of a database that is down.
func newEnvWithDB(t *testing.T, db *gorm.DB) *env {
	t.Helper()
	return newReplica(t, db, miniredis.RunT(t).Addr(),
		authntest.New(), &stubForum{threads: map[string]bool{}, names: map[string]string{}})
}

// newReplicas returns two instances of the service - two routers, two hubs,
// two gRPC servers - sharing one database, one Redis, and the same auth and
// forum. That is what two replicas behind a load balancer are.
func newReplicas(t *testing.T) (a, b *env) {
	t.Helper()
	db, redisAddr := testdb.New(t), miniredis.RunT(t).Addr()
	auth, forum := authntest.New(), &stubForum{threads: map[string]bool{}, names: map[string]string{}}
	return newReplica(t, db, redisAddr, auth, forum), newReplica(t, db, redisAddr, auth, forum)
}

// newReplica starts one instance of the service against the given
// dependencies.
func newReplica(t *testing.T, db *gorm.DB, redisAddr string, auth *authntest.Fake, forum *stubForum) *env {
	t.Helper()

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = rdb.Close() })

	e := &env{t: t, db: db, auth: auth, forum: forum}

	hub := realtime.NewHub(rdb, "test:chat:events")
	handler, chatH := api.NewRouter(&api.Server{
		DB: db, Redis: rdb, Hub: hub, Verifier: e.auth, Forum: e.forum,
		// High enough that no test trips the limiter by accident.
		Cfg: &config.Config{RateLimitRPS: 1000, RateLimitBurst: 1000, WSReverifyInterval: time.Hour},
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("starting hub: %v", err)
	}

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	e.url = ts.URL

	lis := bufconn.Listen(1 << 16)
	grpcServer := rpc.NewChatServer(chatH.Inbox, chatH.Presence, "")
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dialling own grpc server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e.peer = chatv1.NewChatServiceClient(conn)
	e.chat = chatH

	return e
}

type obj = map[string]any

// do sends a request and decodes the JSON response into out, when given.
func (e *env) do(method, path, token string, body, out any) int {
	e.t.Helper()

	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			e.t.Fatalf("encoding body: %v", err)
		}
	}
	req, err := http.NewRequest(method, e.url+path, bytes.NewReader(payload))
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

// room creates a room and returns its id.
func (e *env) room(token, kind string) string {
	e.t.Helper()
	var out struct{ ID string }
	e.must(http.StatusCreated, "POST", "/rooms", token, obj{"name": "room", "kind": kind}, &out)
	return out.ID
}

// socket is a test client for /ws.
type socket struct {
	t  *testing.T
	ws *websocket.Conn
}

func (e *env) socket(token string) *socket {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.url, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		e.t.Fatalf("dialling socket: %v", err)
	}
	e.t.Cleanup(func() { _ = ws.CloseNow() })

	s := &socket{t: e.t, ws: ws}
	s.expect("ready")
	return s
}

func (s *socket) send(frame obj) {
	s.t.Helper()
	b, _ := json.Marshal(frame)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.ws.Write(ctx, websocket.MessageText, b); err != nil {
		s.t.Fatalf("writing frame: %v", err)
	}
}

// next returns the next frame, whatever it is.
func (s *socket) next() obj {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, data, err := s.ws.Read(ctx)
	if err != nil {
		s.t.Fatalf("reading frame: %v", err)
	}
	var frame obj
	if err := json.Unmarshal(data, &frame); err != nil {
		s.t.Fatalf("frame is not JSON: %s", data)
	}
	return frame
}

// expect reads frames until one of the wanted type arrives, skipping others.
func (s *socket) expect(frameType string) obj {
	s.t.Helper()
	for range 20 {
		if frame := s.next(); frame["type"] == frameType {
			return frame
		}
	}
	s.t.Fatalf("no %q frame arrived", frameType)
	return nil
}

func data(frame obj) obj { return frame["data"].(obj) }

func TestEverythingNeedsAUsableToken(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_held")
	e.auth.Suspend("ngp_held")
	e.auth.Issue("ngp_ok")

	if got := e.do("GET", "/rooms", "", nil, nil); got != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", got)
	}
	if got := e.do("GET", "/rooms/public", "ngp_nobody", nil, nil); got != http.StatusUnauthorized {
		t.Errorf("unknown token = %d, want 401", got)
	}
	if got := e.do("GET", "/rooms", "ngp_held", nil, nil); got != http.StatusForbidden {
		t.Errorf("suspended token = %d, want 403", got)
	}
	e.auth.SetDown(true)
	if got := e.do("GET", "/rooms", "ngp_ok", nil, nil); got != http.StatusServiceUnavailable {
		t.Errorf("auth down = %d, want 503, never 401", got)
	}
}

func TestPublicRoomLifecycle(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")

	var created struct {
		ID, Kind  string
		Role      *string
		CreatedBy string `json:"created_by"`
	}
	e.must(http.StatusCreated, "POST", "/rooms", "ngp_alice", obj{"name": " Lobby "}, &created)
	if created.Kind != "public" || created.Role == nil || *created.Role != "owner" || created.CreatedBy != alice.ID.String() {
		t.Fatalf("created room = %+v, want a public room owned by alice", created)
	}
	room := "/rooms/" + created.ID

	for _, bad := range []obj{{"name": ""}, {"name": "x", "kind": "direct"}, {"name": "x", "kind": "secret"}, {"name": strings.Repeat("n", 81)}} {
		if got := e.do("POST", "/rooms", "ngp_alice", bad, nil); got != http.StatusBadRequest {
			t.Errorf("POST /rooms %v = %d, want 400", bad, got)
		}
	}

	// Bob can find it and look before joining, but not speak.
	var listing struct{ Rooms []struct{ ID string } }
	e.must(http.StatusOK, "GET", "/rooms/public", "ngp_bob", nil, &listing)
	if len(listing.Rooms) != 1 || listing.Rooms[0].ID != created.ID {
		t.Errorf("public rooms = %+v", listing.Rooms)
	}
	e.must(http.StatusOK, "GET", room+"/messages", "ngp_bob", nil, nil)
	if got := e.do("POST", room+"/messages", "ngp_bob", obj{"body": "hi"}, nil); got != http.StatusForbidden {
		t.Errorf("posting before joining = %d, want 403", got)
	}
	e.must(http.StatusOK, "GET", "/rooms", "ngp_bob", nil, &listing)
	if len(listing.Rooms) != 0 {
		t.Errorf("bob's rooms before joining = %+v, want none", listing.Rooms)
	}

	// Joining twice is one membership.
	e.must(http.StatusOK, "POST", room+"/join", "ngp_bob", nil, nil)
	e.must(http.StatusOK, "POST", room+"/join", "ngp_bob", nil, nil)
	var members struct{ Members []struct{ Role string } }
	e.must(http.StatusOK, "GET", room+"/members", "ngp_bob", nil, &members)
	if len(members.Members) != 2 || members.Members[0].Role != "owner" || members.Members[1].Role != "member" {
		t.Errorf("members = %+v, want alice as owner and bob once as member", members.Members)
	}

	for _, bad := range []string{"", "   ", strings.Repeat("x", 4001)} {
		if got := e.do("POST", room+"/messages", "ngp_bob", obj{"body": bad}, nil); got != http.StatusBadRequest {
			t.Errorf("message of %d chars = %d, want 400", len(bad), got)
		}
	}
	for i := range 5 {
		e.must(http.StatusCreated, "POST", room+"/messages", "ngp_bob", obj{"body": fmt.Sprint("m", i)}, nil)
	}

	// History is newest first and pages backwards without repeats.
	var bodies []string
	path := room + "/messages?limit=2"
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
		var page struct {
			Messages   []struct{ Body string }
			NextBefore *int64 `json:"next_before"`
		}
		e.must(http.StatusOK, "GET", path, "ngp_alice", nil, &page)
		for _, m := range page.Messages {
			bodies = append(bodies, m.Body)
		}
		if page.NextBefore == nil {
			break
		}
		path = fmt.Sprintf("%s/messages?limit=2&before=%d", room, *page.NextBefore)
	}
	if got, want := strings.Join(bodies, ","), "m4,m3,m2,m1,m0"; got != want {
		t.Errorf("history = %q, want %q", got, want)
	}

	e.must(http.StatusNoContent, "POST", room+"/leave", "ngp_bob", nil, nil)
	if got := e.do("POST", room+"/leave", "ngp_bob", nil, nil); got != http.StatusNotFound {
		t.Errorf("leaving twice = %d, want 404", got)
	}
	if got := e.do("POST", room+"/messages", "ngp_bob", obj{"body": "still here?"}, nil); got != http.StatusForbidden {
		t.Errorf("posting after leaving = %d, want 403", got)
	}
}

// A private room must be indistinguishable from one that does not exist.
func TestPrivateRoomsAreInvisibleToOutsiders(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	carol := e.auth.Issue("ngp_carol")
	e.auth.Issue("ngp_mod", models.PermModerate)

	id := e.room("ngp_alice", "private")
	room := "/rooms/" + id

	var listing struct{ Rooms []struct{ ID string } }
	e.must(http.StatusOK, "GET", "/rooms/public", "ngp_bob", nil, &listing)
	if len(listing.Rooms) != 0 {
		t.Errorf("a private room was listed publicly: %+v", listing.Rooms)
	}
	for _, probe := range []struct{ method, path string }{
		{"GET", room}, {"GET", room + "/messages"}, {"GET", room + "/members"},
		{"POST", room + "/join"}, {"POST", room + "/leave"},
	} {
		if got := e.do(probe.method, probe.path, "ngp_bob", nil, nil); got != http.StatusNotFound {
			t.Errorf("%s %s as an outsider = %d, want 404", probe.method, probe.path, got)
		}
	}
	// Same answer as posting to a room that does not exist at all.
	missing := e.do("POST", "/rooms/"+uuid.NewString()+"/messages", "ngp_bob", obj{"body": "x"}, nil)
	if got := e.do("POST", room+"/messages", "ngp_bob", obj{"body": "x"}, nil); got != missing {
		t.Errorf("posting to a private room = %d but to a missing room = %d; the difference reveals the room", got, missing)
	}

	// Only the owner brings people in.
	e.must(http.StatusNoContent, "POST", room+"/members", "ngp_alice", obj{"actor_id": bob.ID}, nil)
	e.must(http.StatusOK, "GET", room, "ngp_bob", nil, nil)
	if got := e.do("POST", room+"/members", "ngp_bob", obj{"actor_id": carol.ID}, nil); got != http.StatusForbidden {
		t.Errorf("a member adding someone = %d, want 403", got)
	}
	if got := e.do("DELETE", room+"/members/"+bob.ID.String(), "ngp_carol", nil, nil); got != http.StatusNotFound {
		t.Errorf("an outsider removing a member = %d, want 404", got)
	}

	// A moderator sees the room without being in it, and can remove a member.
	e.must(http.StatusOK, "GET", room+"/messages", "ngp_mod", nil, nil)
	e.must(http.StatusNoContent, "DELETE", room+"/members/"+bob.ID.String(), "ngp_mod", nil, nil)
	if got := e.do("GET", room, "ngp_bob", nil, nil); got != http.StatusNotFound {
		t.Errorf("the room after being removed = %d, want 404", got)
	}
}

func TestDirectRooms(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_carol")

	type dm struct {
		ID, Kind string
		PeerID   string `json:"peer_id"`
	}
	var first, again, mirrored dm
	e.must(http.StatusCreated, "POST", "/dms", "ngp_alice", obj{"actor_id": bob.ID}, &first)
	e.must(http.StatusOK, "POST", "/dms", "ngp_alice", obj{"actor_id": bob.ID}, &again)
	e.must(http.StatusOK, "POST", "/dms", "ngp_bob", obj{"actor_id": alice.ID}, &mirrored)

	if first.Kind != "direct" || again.ID != first.ID || mirrored.ID != first.ID {
		t.Fatalf("rooms = %s, %s, %s; want one direct room whoever asks", first.ID, again.ID, mirrored.ID)
	}
	if first.PeerID != bob.ID.String() || mirrored.PeerID != alice.ID.String() {
		t.Errorf("peer ids = %s / %s; each side should see the other", first.PeerID, mirrored.PeerID)
	}

	room := "/rooms/" + first.ID
	e.must(http.StatusCreated, "POST", room+"/messages", "ngp_bob", obj{"body": "hey"}, nil)
	if got := e.do("GET", room, "ngp_carol", nil, nil); got != http.StatusNotFound {
		t.Errorf("a third party reading a direct room = %d, want 404", got)
	}
	if got := e.do("POST", room+"/leave", "ngp_alice", nil, nil); got != http.StatusBadRequest {
		t.Errorf("leaving a direct room = %d, want 400", got)
	}
	if got := e.do("POST", room+"/members", "ngp_alice", obj{"actor_id": uuid.New()}, nil); got != http.StatusBadRequest {
		t.Errorf("adding a third member to a direct room = %d, want 400", got)
	}
	if got := e.do("POST", "/dms", "ngp_alice", obj{"actor_id": alice.ID}, nil); got != http.StatusBadRequest {
		t.Errorf("a direct room with oneself = %d, want 400", got)
	}
}

// Both people opening the conversation at the same moment must end up in the
// same room, not one each.
func TestConcurrentDirectRoomCreationYieldsOneRoom(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")

	const attempts = 12
	ids := make([]string, attempts)
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, peer := "ngp_alice", bob.ID
			if i%2 == 1 {
				token, peer = "ngp_bob", alice.ID
			}
			var out struct{ ID string }
			if status := e.do("POST", "/dms", token, obj{"actor_id": peer}, &out); status != http.StatusOK && status != http.StatusCreated {
				t.Errorf("attempt %d = %d", i, status)
			}
			ids[i] = out.ID
		}()
	}
	wg.Wait()

	for i, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("attempt %d got room %q, attempt 0 got %q; want a single room", i, id, ids[0])
		}
	}
}

func TestRoomsAttachedToForumThreads(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	thread := uuid.NewString()
	e.forum.threads[thread] = true

	if got := e.do("POST", "/rooms", "ngp_alice", obj{"name": "x", "thread_id": uuid.NewString()}, nil); got != http.StatusNotFound {
		t.Errorf("attaching to an unknown thread = %d, want 404", got)
	}
	// The forum being unreachable must not be read as permission.
	e.forum.setDown(true)
	if got := e.do("POST", "/rooms", "ngp_alice", obj{"name": "x", "thread_id": thread}, nil); got != http.StatusServiceUnavailable {
		t.Errorf("attaching while the forum is down = %d, want 503", got)
	}
	e.forum.setDown(false)

	var created struct {
		ID       string
		ThreadID string `json:"thread_id"`
	}
	e.must(http.StatusCreated, "POST", "/rooms", "ngp_alice", obj{"name": "x", "thread_id": thread}, &created)
	if created.ThreadID != thread {
		t.Errorf("thread_id = %q, want %q", created.ThreadID, thread)
	}
	if got := e.do("POST", "/rooms", "ngp_alice", obj{"name": "y", "thread_id": thread}, nil); got != http.StatusConflict {
		t.Errorf("a second room for the same thread = %d, want 409", got)
	}

	e.room("ngp_alice", "public") // unrelated; must not match the filter
	var listing struct{ Rooms []struct{ ID string } }
	e.must(http.StatusOK, "GET", "/rooms/public?thread_id="+thread, "ngp_alice", nil, &listing)
	if len(listing.Rooms) != 1 || listing.Rooms[0].ID != created.ID {
		t.Errorf("rooms for the thread = %+v, want exactly the attached one", listing.Rooms)
	}
}

func TestMemberListIsDecoratedFromForumAndPresence(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.forum.names[alice.ID.String()] = "Alice"

	id := e.room("ngp_alice", "public")
	e.must(http.StatusOK, "POST", "/rooms/"+id+"/join", "ngp_bob", nil, nil)
	e.socket("ngp_alice") // alice is online; bob is not

	type member struct {
		ActorID     string  `json:"actor_id"`
		DisplayName *string `json:"display_name"`
		Online      *bool
	}
	var out struct{ Members []member }
	e.must(http.StatusOK, "GET", "/rooms/"+id+"/members", "ngp_bob", nil, &out)
	if len(out.Members) != 2 {
		t.Fatalf("members = %+v", out.Members)
	}
	a, b := out.Members[0], out.Members[1]
	if a.ActorID != alice.ID.String() || a.DisplayName == nil || *a.DisplayName != "Alice" || a.Online == nil || !*a.Online {
		t.Errorf("alice = %+v, want named Alice and online", a)
	}
	if b.ActorID != bob.ID.String() || b.DisplayName != nil || b.Online == nil || *b.Online {
		t.Errorf("bob = %+v, want no name and offline", b)
	}

	// Names decorate the list; the forum being down must not cost the list.
	e.forum.setDown(true)
	e.must(http.StatusOK, "GET", "/rooms/"+id+"/members", "ngp_bob", nil, &out)
	if len(out.Members) != 2 || out.Members[0].DisplayName != nil {
		t.Errorf("members while the forum is down = %+v, want both listed, unnamed", out.Members)
	}
}

func TestEditingAndDeletingMessages(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_mod", models.PermModerate)

	id := e.room("ngp_alice", "public")
	e.must(http.StatusOK, "POST", "/rooms/"+id+"/join", "ngp_bob", nil, nil)
	var msg struct{ ID int64 }
	e.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_bob", obj{"body": "helo"}, &msg)
	path := fmt.Sprintf("/messages/%d", msg.ID)

	if got := e.do("PATCH", path, "ngp_alice", obj{"body": "hijacked"}, nil); got != http.StatusNotFound {
		t.Errorf("editing someone else's message = %d, want 404", got)
	}
	if got := e.do("PATCH", path, "ngp_mod", obj{"body": "moderated"}, nil); got != http.StatusNotFound {
		t.Errorf("a moderator editing a message = %d, want 404", got)
	}
	var edited struct {
		Body     string
		EditedAt *time.Time `json:"edited_at"`
	}
	e.must(http.StatusOK, "PATCH", path, "ngp_bob", obj{"body": "hello"}, &edited)
	if edited.Body != "hello" || edited.EditedAt == nil {
		t.Errorf("edited = %+v", edited)
	}

	if got := e.do("DELETE", path, "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("deleting someone else's message = %d, want 404", got)
	}
	e.must(http.StatusNoContent, "DELETE", path, "ngp_mod", nil, nil)

	var page struct {
		Messages []struct {
			Body    string
			Deleted bool
		}
	}
	e.must(http.StatusOK, "GET", "/rooms/"+id+"/messages", "ngp_alice", nil, &page)
	if len(page.Messages) != 1 || !page.Messages[0].Deleted || page.Messages[0].Body != "" {
		t.Errorf("history after delete = %+v, want one empty placeholder", page.Messages)
	}
	if got := e.do("PATCH", path, "ngp_bob", obj{"body": "back"}, nil); got != http.StatusNotFound {
		t.Errorf("editing a deleted message = %d, want 404", got)
	}
}

func TestSocketConversation(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	a, b := e.socket("ngp_alice"), e.socket("ngp_bob")

	// A room created after the socket opened: the creator's socket is
	// subscribed to it by the membership event, with no reconnect.
	id := e.room("ngp_alice", "public")
	if joined := a.expect("member.joined"); data(joined)["actor_id"] != alice.ID.String() || data(joined)["room_id"] != id {
		t.Fatalf("alice's member.joined = %v", joined)
	}

	// Bob is not in the room yet, so the socket refuses him too.
	b.send(obj{"type": "message.send", "room_id": id, "body": "let me in", "ref": "early"})
	if refused := b.expect("error"); refused["ref"] != "early" || data(refused)["code"] != "not_member" {
		t.Errorf("sending to a room before joining = %v", refused)
	}
	b.send(obj{"type": "typing", "room_id": id, "ref": "early-typing"})
	if refused := b.expect("error"); data(refused)["code"] != "not_member" {
		t.Errorf("typing in a room before joining = %v", refused)
	}

	e.must(http.StatusOK, "POST", "/rooms/"+id+"/join", "ngp_bob", nil, nil)
	if joined := a.expect("member.joined"); data(joined)["actor_id"] != bob.ID.String() {
		t.Errorf("alice was told %v joined, want bob", joined)
	}
	b.expect("member.joined")

	// Sent over the socket: the sender gets an ack carrying their ref, and
	// the whole room - sender included - gets the message.
	a.send(obj{"type": "message.send", "room_id": id, "body": "hello bob", "ref": "m1"})
	ack := a.expect("ack")
	if ack["ref"] != "m1" || data(ack)["body"] != "hello bob" {
		t.Errorf("ack = %v", ack)
	}
	a.expect("message.created")
	if got := b.expect("message.created"); data(got)["body"] != "hello bob" || data(got)["author_id"] != alice.ID.String() {
		t.Errorf("bob received %v", got)
	}

	// Sent over REST: same event, same room.
	e.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_bob", obj{"body": "hello alice"}, nil)
	if got := a.expect("message.created"); data(got)["body"] != "hello alice" {
		t.Errorf("alice received %v", got)
	}
	b.expect("message.created")

	b.send(obj{"type": "typing", "room_id": id})
	if got := a.expect("typing"); data(got)["actor_id"] != bob.ID.String() {
		t.Errorf("typing = %v", got)
	}
	b.expect("typing")

	a.send(obj{"type": "message.send", "room_id": id, "body": "   ", "ref": "blank"})
	if refused := a.expect("error"); refused["ref"] != "blank" || data(refused)["code"] != "bad_body" {
		t.Errorf("blank message = %v", refused)
	}

	// Bob leaves: he is told so, and hears nothing said afterwards.
	e.must(http.StatusNoContent, "POST", "/rooms/"+id+"/leave", "ngp_bob", nil, nil)
	if left := b.expect("member.left"); data(left)["actor_id"] != bob.ID.String() {
		t.Errorf("bob's member.left = %v", left)
	}
	a.expect("member.left")

	e.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_alice", obj{"body": "now that he's gone"}, nil)
	a.expect("message.created")
	// A notification addressed to bob is the next thing he must see. Had he
	// still been subscribed, the message above would arrive first.
	if _, err := e.peer.Notify(context.Background(), &chatv1.NotifyRequest{
		ActorIds:     []string{bob.ID.String()},
		Notification: &chatv1.Notification{Kind: "test.marker", Title: "marker"},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := b.next(); got["type"] != "notification" {
		t.Fatalf("after leaving, bob's next frame was %v; he is still receiving the room", got)
	}
}

func TestPresenceIsAnnouncedToSharedRooms(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_carol")

	// Alice and bob share two rooms; carol shares none.
	for range 2 {
		id := e.room("ngp_alice", "public")
		e.must(http.StatusOK, "POST", "/rooms/"+id+"/join", "ngp_bob", nil, nil)
	}
	a, c := e.socket("ngp_alice"), e.socket("ngp_carol")
	// Alice's own arrival is announced to her rooms, which include her.
	if own := a.expect("presence"); data(own)["actor_id"] != alice.ID.String() || data(own)["online"] != true {
		t.Fatalf("presence = %v, want alice's own arrival", own)
	}

	first := e.socket("ngp_bob")
	online := a.expect("presence")
	if data(online)["actor_id"] != bob.ID.String() || data(online)["online"] != true {
		t.Fatalf("presence = %v, want bob online", online)
	}

	// A second socket for bob changes nothing: he was already online.
	second := e.socket("ngp_bob")
	_ = first.ws.Close(websocket.StatusNormalClosure, "")
	// One socket closing while another remains is not going offline.

	_ = second.ws.Close(websocket.StatusNormalClosure, "")
	offline := a.expect("presence")
	if data(offline)["actor_id"] != bob.ID.String() || data(offline)["online"] != false {
		t.Fatalf("presence = %v, want bob offline; a duplicate online or an early offline was announced", offline)
	}

	// Carol shares no room with anyone, so she was told nothing. Her own new
	// room must be the first thing her socket hears about.
	e.must(http.StatusCreated, "POST", "/rooms", "ngp_carol", obj{"name": "carol's"}, nil)
	if got := c.next(); got["type"] != "member.joined" {
		t.Fatalf("carol's first frame was %v; presence leaked to someone sharing no room", got)
	}
}

func TestNotifyAndPresenceOverGRPC(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	offline := uuid.New()
	ctx := context.Background()

	// Two sockets for alice: both are hers, so both hear it.
	a1, a2 := e.socket("ngp_alice"), e.socket("ngp_alice")
	b := e.socket("ngp_bob")

	presence, err := e.peer.GetPresence(ctx, &chatv1.GetPresenceRequest{
		ActorIds: []string{offline.String(), alice.ID.String(), bob.ID.String()},
	})
	if err != nil {
		t.Fatalf("GetPresence: %v", err)
	}
	if got := presence.GetOnlineActorIds(); len(got) != 2 || got[0] != alice.ID.String() || got[1] != bob.ID.String() {
		t.Errorf("online = %v, want alice and bob in request order", got)
	}

	resp, err := e.peer.Notify(ctx, &chatv1.NotifyRequest{
		ActorIds: []string{alice.ID.String(), offline.String()},
		Notification: &chatv1.Notification{
			Kind: "forum.reply", Title: "Bob replied to Hello", Body: "hi alice", Link: "/threads/1",
		},
	})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if resp.GetOnlineRecipients() != 1 {
		t.Errorf("online_recipients = %d, want 1 (alice; the other recipient has no socket)", resp.GetOnlineRecipients())
	}
	for _, s := range []*socket{a1, a2} {
		got := s.expect("notification")
		if d := data(got)["notification"].(obj); d["kind"] != "forum.reply" || d["title"] != "Bob replied to Hello" || d["link"] != "/threads/1" {
			t.Errorf("notification = %v", got)
		}
	}

	// Bob was not a recipient. A notification to him must be the first one
	// he sees.
	if _, err := e.peer.Notify(ctx, &chatv1.NotifyRequest{
		ActorIds:     []string{bob.ID.String()},
		Notification: &chatv1.Notification{Kind: "test.marker", Title: "for bob"},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := b.expect("notification"); data(got)["notification"].(obj)["title"] != "for bob" {
		t.Errorf("bob received %v; a notification for alice leaked to him", got)
	}

	for name, req := range map[string]*chatv1.NotifyRequest{
		"no notification": {ActorIds: []string{alice.ID.String()}},
		"bad actor id":    {ActorIds: []string{"nope"}, Notification: &chatv1.Notification{Kind: "k", Title: "t"}},
		"too many actors": {ActorIds: make([]string, 201), Notification: &chatv1.Notification{Kind: "k", Title: "t"}},
		"oversized body":  {ActorIds: []string{alice.ID.String()}, Notification: &chatv1.Notification{Kind: "k", Title: "t", Body: strings.Repeat("x", 501)}},
	} {
		if _, err := e.peer.Notify(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: code = %s, want INVALID_ARGUMENT", name, status.Code(err))
		}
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
