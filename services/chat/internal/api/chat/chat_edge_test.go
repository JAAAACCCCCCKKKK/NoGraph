package chat_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/chat/v1"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Input that cannot be right is refused before it reaches the database, with
// a 400 rather than a 404 or a 500.
func TestMalformedInputIs400(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	room := "/rooms/" + e.room("ngp_alice", "public")

	var msg struct{ ID int64 }
	e.must(http.StatusCreated, "POST", room+"/messages", "ngp_alice", obj{"body": "hi"}, &msg)
	message := fmt.Sprintf("/messages/%d", msg.ID)

	cases := []struct {
		name, method, path string
		body               any
	}{
		{"room id not a uuid", "GET", "/rooms/nope", nil},
		{"room id not a uuid, join", "POST", "/rooms/nope/join", nil},
		{"room id not a uuid, messages", "POST", "/rooms/nope/messages", obj{"body": "x"}},
		{"message id not a number", "PATCH", "/messages/nope", obj{"body": "x"}},
		{"message id zero", "DELETE", "/messages/0", nil},
		{"member id not a uuid", "DELETE", room + "/members/nope", nil},
		{"before not a number", "GET", room + "/messages?before=nope", nil},
		{"before zero", "GET", room + "/messages?before=0", nil},
		{"thread filter not a uuid", "GET", "/rooms/public?thread_id=nope", nil},

		{"room thread_id not a uuid", "POST", "/rooms", obj{"name": "x", "thread_id": "nope"}},
		{"room with an unknown field", "POST", "/rooms", obj{"name": "x", "owner": "me"}},
		{"room not json", "POST", "/rooms", "nope"},

		{"dm actor not a uuid", "POST", "/dms", obj{"actor_id": "nope"}},
		{"dm not json", "POST", "/dms", "nope"},

		{"new member not a uuid", "POST", room + "/members", obj{"actor_id": "nope"}},
		{"new member not json", "POST", room + "/members", "nope"},

		{"message not json", "POST", room + "/messages", "nope"},
		{"edit to nothing", "PATCH", message, obj{"body": "  "}},
		{"edit too long", "PATCH", message, obj{"body": strings.Repeat("x", 4001)}},
		{"edit not json", "PATCH", message, "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out struct{ Error string }
			if got := e.do(tc.method, tc.path, "ngp_alice", tc.body, &out); got != http.StatusBadRequest {
				t.Fatalf("%s %s = %d, want 400", tc.method, tc.path, got)
			}
			if out.Error == "" {
				t.Error(`a 400 must carry an {"error": ...} body saying what was wrong`)
			}
		})
	}
}

func TestUnknownResourcesAre404(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	room := "/rooms/" + uuid.NewString()

	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", room, nil},
		{"POST", room + "/join", nil},
		{"POST", room + "/leave", nil},
		{"GET", room + "/members", nil},
		{"POST", room + "/members", obj{"actor_id": uuid.New()}},
		{"DELETE", room + "/members/" + uuid.NewString(), nil},
		{"GET", room + "/messages", nil},
		{"PATCH", "/messages/999999", obj{"body": "x"}},
		{"DELETE", "/messages/999999", nil},
	} {
		if got := e.do(tc.method, tc.path, "ngp_alice", tc.body, nil); got != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, got)
		}
	}
}

func TestMembershipRules(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	carol := e.auth.Issue("ngp_carol")
	e.auth.Issue("ngp_mod", models.PermModerate)

	id := e.room("ngp_alice", "private")
	room := "/rooms/" + id
	members := func() string {
		var out struct {
			Members []struct {
				ActorID string `json:"actor_id"`
				Role    string
			}
		}
		e.must(http.StatusOK, "GET", room+"/members", "ngp_alice", nil, &out)
		var roles []string
		for _, m := range out.Members {
			roles = append(roles, m.Role)
		}
		return strings.Join(roles, ",")
	}

	// Adding is idempotent: twice is one membership.
	e.must(http.StatusNoContent, "POST", room+"/members", "ngp_alice", obj{"actor_id": bob.ID}, nil)
	e.must(http.StatusNoContent, "POST", room+"/members", "ngp_alice", obj{"actor_id": bob.ID}, nil)
	e.must(http.StatusNoContent, "POST", room+"/members", "ngp_alice", obj{"actor_id": carol.ID}, nil)
	if got := members(); got != "owner,member,member" {
		t.Fatalf("members = %s, want the owner and two members", got)
	}

	// A private room cannot be joined, even by someone who can see it.
	if got := e.do("POST", room+"/join", "ngp_mod", nil, nil); got != http.StatusForbidden {
		t.Errorf("a moderator joining a private room = %d, want 403", got)
	}
	// Joining a room you are already in is fine, whatever its kind.
	e.must(http.StatusOK, "POST", room+"/join", "ngp_bob", nil, nil)

	// A member may remove themselves but nobody else.
	if got := e.do("DELETE", room+"/members/"+carol.ID.String(), "ngp_bob", nil, nil); got != http.StatusForbidden {
		t.Errorf("a member removing another member = %d, want 403", got)
	}
	if got := e.do("DELETE", room+"/members/"+alice.ID.String(), "ngp_bob", nil, nil); got != http.StatusForbidden {
		t.Errorf("a member removing the owner = %d, want 403", got)
	}
	e.must(http.StatusNoContent, "DELETE", room+"/members/"+bob.ID.String(), "ngp_bob", nil, nil)

	// The owner may remove anyone; removing someone who is not there is 404.
	e.must(http.StatusNoContent, "DELETE", room+"/members/"+carol.ID.String(), "ngp_alice", nil, nil)
	if got := e.do("DELETE", room+"/members/"+carol.ID.String(), "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("removing someone who already left = %d, want 404", got)
	}
	if got := members(); got != "owner" {
		t.Errorf("members = %s, want only the owner left", got)
	}

	// The owner can leave too. The room then has no owner, and only a
	// moderator can still see it.
	e.must(http.StatusNoContent, "POST", room+"/leave", "ngp_alice", nil, nil)
	if got := e.do("GET", room, "ngp_alice", nil, nil); got != http.StatusNotFound {
		t.Errorf("a private room after leaving it = %d, want 404", got)
	}
	e.must(http.StatusOK, "GET", room, "ngp_mod", nil, nil)
}

func TestDirectRoomMembershipIsFixed(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	bob := e.auth.Issue("ngp_bob")
	e.auth.Issue("ngp_mod", models.PermModerate)

	var dm struct{ ID string }
	e.must(http.StatusCreated, "POST", "/dms", "ngp_alice", obj{"actor_id": bob.ID}, &dm)
	room := "/rooms/" + dm.ID

	// Neither side owns it, so neither may remove the other.
	if got := e.do("DELETE", room+"/members/"+bob.ID.String(), "ngp_alice", nil, nil); got != http.StatusForbidden {
		t.Errorf("one side of a direct room removing the other = %d, want 403", got)
	}
	// And nobody who otherwise could - a member removing themselves, a
	// moderator removing anyone - may either: with one side gone it would be
	// a room nobody could be added to.
	if got := e.do("DELETE", room+"/members/"+alice.ID.String(), "ngp_alice", nil, nil); got != http.StatusBadRequest {
		t.Errorf("removing yourself from a direct room = %d, want 400", got)
	}
	if got := e.do("DELETE", room+"/members/"+bob.ID.String(), "ngp_mod", nil, nil); got != http.StatusBadRequest {
		t.Errorf("a moderator removing a member of a direct room = %d, want 400", got)
	}
	// A direct room is never listed publicly, and cannot be joined.
	var listing struct{ Rooms []any }
	e.must(http.StatusOK, "GET", "/rooms/public", "ngp_mod", nil, &listing)
	if len(listing.Rooms) != 0 {
		t.Errorf("public listing = %v, want it empty", listing.Rooms)
	}
	if got := e.do("POST", room+"/join", "ngp_mod", nil, nil); got != http.StatusForbidden {
		t.Errorf("joining a direct room = %d, want 403", got)
	}
	// Both sides see it among their rooms.
	for _, token := range []string{"ngp_alice", "ngp_bob"} {
		e.must(http.StatusOK, "GET", "/rooms", token, nil, &listing)
		if len(listing.Rooms) != 1 {
			t.Errorf("%s's rooms = %v, want the direct room", token, listing.Rooms)
		}
	}
}

// Many people joining at once, and one person joining many times at once,
// must produce exactly one membership each.
func TestConcurrentJoinsAreOneMembershipEach(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_owner")
	id := e.room("ngp_owner", "public")

	const joiners = 6
	var wg sync.WaitGroup
	for i := range joiners {
		token := fmt.Sprint("ngp_joiner", i)
		e.auth.Issue(token)
		for range 3 { // each joins three times at once
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := e.do("POST", "/rooms/"+id+"/join", token, nil, nil); got != http.StatusOK {
					t.Errorf("join = %d, want 200", got)
				}
			}()
		}
	}
	wg.Wait()

	var out struct{ Members []any }
	e.must(http.StatusOK, "GET", "/rooms/"+id+"/members", "ngp_owner", nil, &out)
	if len(out.Members) != 1+joiners {
		t.Errorf("%d members after %d people joined three times each, want %d", len(out.Members), joiners, 1+joiners)
	}
}

// ?limit= is clamped rather than trusted or rejected.
func TestPageSizeIsClamped(t *testing.T) {
	e := newEnv(t)
	alice := e.auth.Issue("ngp_alice")
	id := e.room("ngp_alice", "public")

	// Written directly: the per-actor rate limit rightly stops one caller
	// posting this fast.
	messages := make([]models.Message, 120)
	for i := range messages {
		messages[i] = models.Message{RoomID: uuid.MustParse(id), AuthorID: alice.ID, Body: "bulk"}
	}
	if err := e.db.Create(&messages).Error; err != nil {
		t.Fatalf("seeding messages: %v", err)
	}

	for query, want := range map[string]int{
		"":            50,  // the default
		"?limit=5":    5,   // as asked
		"?limit=1000": 100, // the maximum, not a thousand
		"?limit=0":    50,  // nonsense falls back to the default
		"?limit=many": 50,
	} {
		var page struct{ Messages []any }
		e.must(http.StatusOK, "GET", "/rooms/"+id+"/messages"+query, "ngp_alice", nil, &page)
		if len(page.Messages) != want {
			t.Errorf("messages%s returned %d, want %d", query, len(page.Messages), want)
		}
	}
}

// With the database gone every route answers 500 with the same opaque body,
// a socket cannot open, and readiness - not liveness - reports it.
func TestDatabaseOutageIsA500ThatLeaksNothing(t *testing.T) {
	e := newEnvWithDB(t, brokenDB(t))
	e.auth.Issue("ngp_alice")
	id := uuid.NewString()

	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/rooms", nil},
		{"GET", "/rooms/public", nil},
		{"POST", "/rooms", obj{"name": "x"}},
		{"POST", "/dms", obj{"actor_id": uuid.New()}},
		{"GET", "/rooms/" + id, nil},
		{"POST", "/rooms/" + id + "/join", nil},
		{"GET", "/rooms/" + id + "/members", nil},
		{"GET", "/rooms/" + id + "/messages", nil},
		{"POST", "/rooms/" + id + "/messages", obj{"body": "x"}},
		{"PATCH", "/messages/1", obj{"body": "x"}},
		{"DELETE", "/messages/1", nil},
	} {
		var out struct{ Error string }
		if got := e.do(tc.method, tc.path, "ngp_alice", tc.body, &out); got != http.StatusInternalServerError {
			t.Errorf("%s %s = %d, want 500", tc.method, tc.path, got)
			continue
		}
		if out.Error != "internal server error" {
			t.Errorf("%s %s body = %q; a 500 must not describe its cause", tc.method, tc.path, out.Error)
		}
	}

	// A socket needs the actor's rooms to open. Without them it is closed
	// rather than left open and deaf.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.url, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer ngp_alice"}},
	})
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()
	_, _, err = ws.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Errorf("the socket closed with %d, want %d (internal error)", got, websocket.StatusInternalError)
	}

	if got := e.do("GET", "/healthz", "", nil, nil); got != http.StatusOK {
		t.Errorf("/healthz = %d during a database outage; liveness must not depend on it", got)
	}
	var ready struct{ Checks map[string]string }
	if got := e.do("GET", "/readyz", "", nil, &ready); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d during a database outage, want 503", got)
	}
	if ready.Checks["database"] != "failed" || ready.Checks["redis"] != "ok" {
		t.Errorf("readiness checks = %v, want the database named as the failure", ready.Checks)
	}
}

// Every route carries a budget per actor on top of the per-IP one.
func TestRequestsAreRateLimitedPerActor(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	e.auth.Issue("ngp_bob")

	limited := 0
	for range 60 {
		switch got := e.do("GET", "/rooms", "ngp_alice", nil, nil); got {
		case http.StatusOK:
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Fatalf("unexpected status %d", got)
		}
	}
	if limited == 0 {
		t.Fatal("60 immediate requests from one actor were all admitted; the per-actor budget is not applied")
	}
	if got := e.do("GET", "/rooms", "ngp_bob", nil, nil); got != http.StatusOK {
		t.Errorf("a different actor = %d, want 200; alice's budget leaked onto bob", got)
	}
}

func TestSocketFrameErrors(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	a := e.socket("ngp_alice")

	for _, tc := range []struct {
		frame obj
		code  string
	}{
		{obj{"type": "room.create", "ref": "r"}, "unknown_type"},
		{obj{"type": "message.send", "room_id": "nope", "body": "x", "ref": "r"}, "bad_room"},
		{obj{"type": "message.send", "body": "x", "ref": "r"}, "bad_room"},
		{obj{"type": "typing", "room_id": "nope", "ref": "r"}, "bad_room"},
		// A room that does not exist and a room you are not in are the same
		// answer, so the socket cannot be used to probe for private rooms.
		{obj{"type": "message.send", "room_id": uuid.NewString(), "body": "x", "ref": "r"}, "not_member"},
		{obj{"type": "typing", "room_id": uuid.NewString(), "ref": "r"}, "not_member"},
	} {
		a.send(tc.frame)
		got := a.expect("error")
		if got["ref"] != "r" || data(got)["code"] != tc.code {
			t.Errorf("%v answered %v, want %s", tc.frame, got, tc.code)
		}
	}
}

// Edits and deletions made over REST reach the room's sockets too.
func TestSocketHearsEditsAndDeletions(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	id := e.room("ngp_alice", "public")
	a := e.socket("ngp_alice")

	var msg struct{ ID int64 }
	e.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_alice", obj{"body": "helo"}, &msg)
	a.expect("message.created")

	path := fmt.Sprintf("/messages/%d", msg.ID)
	e.must(http.StatusOK, "PATCH", path, "ngp_alice", obj{"body": "hello"}, nil)
	if got := a.expect("message.updated"); data(got)["body"] != "hello" || data(got)["edited_at"] == nil {
		t.Errorf("message.updated = %v", got)
	}

	e.must(http.StatusNoContent, "DELETE", path, "ngp_alice", nil, nil)
	if got := a.expect("message.deleted"); data(got)["id"] != float64(msg.ID) || data(got)["room_id"] != id {
		t.Errorf("message.deleted = %v", got)
	}
}

// The architecture's central claim: replicas are interchangeable. A socket
// held by one replica must hear what is written through another, and a
// membership change made through one must re-subscribe sockets held by the
// other.
func TestEventsCrossReplicas(t *testing.T) {
	r1, r2 := newReplicas(t)
	alice := r1.auth.Issue("ngp_alice")
	bob := r1.auth.Issue("ngp_bob")

	// Both sockets on replica 1; every write below goes through replica 2.
	a, b := r1.socket("ngp_alice"), r1.socket("ngp_bob")

	id := r2.room("ngp_alice", "public")
	if got := a.expect("member.joined"); data(got)["room_id"] != id || data(got)["actor_id"] != alice.ID.String() {
		t.Fatalf("alice's socket on replica 1 did not hear of the room created through replica 2: %v", got)
	}

	// Bob joins through replica 2. His socket is on replica 1, which never
	// saw the request - only the event - and must subscribe him from that.
	r2.must(http.StatusOK, "POST", "/rooms/"+id+"/join", "ngp_bob", nil, nil)
	b.expect("member.joined")

	r2.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_alice", obj{"body": "across replicas"}, nil)
	for name, s := range map[string]*socket{"alice": a, "bob": b} {
		if got := s.expect("message.created"); data(got)["body"] != "across replicas" {
			t.Errorf("%s's socket on replica 1 received %v", name, got)
		}
	}

	// A message sent over a socket on replica 1 is readable through replica 2.
	b.send(obj{"type": "message.send", "room_id": id, "body": "and back", "ref": "m"})
	b.expect("ack")
	var page struct{ Messages []struct{ Body string } }
	r2.must(http.StatusOK, "GET", "/rooms/"+id+"/messages", "ngp_alice", nil, &page)
	if len(page.Messages) != 2 || page.Messages[0].Body != "and back" {
		t.Errorf("history through replica 2 = %+v", page.Messages)
	}

	// Presence is one answer whichever replica is asked.
	presence, err := r2.peer.GetPresence(context.Background(), &chatv1.GetPresenceRequest{
		ActorIds: []string{alice.ID.String(), bob.ID.String()},
	})
	if err != nil || len(presence.GetOnlineActorIds()) != 2 {
		t.Errorf("replica 2 reports %v online (err %v); both sockets are on replica 1", presence.GetOnlineActorIds(), err)
	}

	// A notification delivered through replica 2 reaches the socket on 1.
	if _, err := r2.peer.Notify(context.Background(), &chatv1.NotifyRequest{
		ActorIds:     []string{bob.ID.String()},
		Notification: &chatv1.Notification{Kind: "test", Title: "from the other replica"},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := b.expect("notification"); data(got)["notification"].(obj)["title"] != "from the other replica" {
		t.Errorf("notification = %v", got)
	}

	// Removed through replica 2: replica 1 unsubscribes his socket.
	r2.must(http.StatusNoContent, "POST", "/rooms/"+id+"/leave", "ngp_bob", nil, nil)
	b.expect("member.left")
	r2.must(http.StatusCreated, "POST", "/rooms/"+id+"/messages", "ngp_alice", obj{"body": "after he left"}, nil)
	if _, err := r2.peer.Notify(context.Background(), &chatv1.NotifyRequest{
		ActorIds:     []string{bob.ID.String()},
		Notification: &chatv1.Notification{Kind: "test", Title: "marker"},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := b.next(); got["type"] != "notification" {
		t.Errorf("after leaving through replica 2, bob's socket on replica 1 next received %v", got)
	}
}

// Two ordering guarantees a client is entitled to build on, asserted on the
// raw frame sequence rather than by skipping to the frame of interest:
// "ready" is the first frame on a socket even when opening it publishes
// events, and a sender's ack precedes the room event for the same message.
func TestFrameOrderingGuarantees(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_alice")
	id := e.room("ngp_alice", "public")

	for range 15 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.url, "http")+"/ws", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer ngp_alice"}},
		})
		if err != nil {
			cancel()
			t.Fatalf("dialling: %v", err)
		}
		s := &socket{t: t, ws: ws}

		// Opening the socket brings alice online, which publishes a presence
		// event to her room - and so to this very socket.
		if first := s.next(); first["type"] != "ready" {
			t.Fatalf("the first frame was %v, want ready", first)
		}

		s.send(obj{"type": "message.send", "room_id": id, "body": "ordered", "ref": "o"})
		var order []string
		for len(order) < 2 {
			if frame := s.next(); frame["type"] == "ack" || frame["type"] == "message.created" {
				order = append(order, frame["type"].(string))
			}
		}
		if order[0] != "ack" {
			t.Fatalf("frames arrived as %v, want the ack first", order)
		}

		_ = ws.Close(websocket.StatusNormalClosure, "")
		cancel()
	}
}

// An actor ID is something a person typed. One that names no token is
// refused, not stored as a member nobody is - in a private room or a public
// one, or as a direct room's peer.
func TestAnActorNobodyIsCannotBeAddedOrMessaged(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_bob")
	nobody := uuid.New()

	for _, kind := range []string{"private", "public"} {
		room := e.room("ngp_bob", kind)
		if got := e.do("POST", "/rooms/"+room+"/members", "ngp_bob", obj{"actor_id": nobody}, nil); got != http.StatusBadRequest {
			t.Errorf("adding an unknown actor to a %s room = %d, want 400", kind, got)
		}
	}
	if got := e.do("POST", "/dms", "ngp_bob", obj{"actor_id": nobody}, nil); got != http.StatusBadRequest {
		t.Errorf("opening a direct room with an unknown actor = %d, want 400", got)
	}
	assertNothingStoredFor(t, e, nobody)
}

// Auth not answering is an outage, never "nobody": 503, and nothing stored.
func TestNamingAnActorWhileAuthCannotSayIsUnavailable(t *testing.T) {
	e := newEnv(t)
	e.auth.Issue("ngp_bob")
	carol := e.auth.Issue("ngp_carol")
	private := e.room("ngp_bob", "private")

	e.auth.SetLookupsDown(true)
	if got := e.do("POST", "/rooms/"+private+"/members", "ngp_bob", obj{"actor_id": carol.ID}, nil); got != http.StatusServiceUnavailable {
		t.Errorf("adding a member while auth cannot say = %d, want 503", got)
	}
	if got := e.do("POST", "/dms", "ngp_bob", obj{"actor_id": carol.ID}, nil); got != http.StatusServiceUnavailable {
		t.Errorf("opening a direct room while auth cannot say = %d, want 503", got)
	}
	assertNothingStoredFor(t, e, carol.ID)

	e.auth.SetLookupsDown(false)
	e.must(http.StatusNoContent, "POST", "/rooms/"+private+"/members", "ngp_bob", obj{"actor_id": carol.ID}, nil)
}

func assertNothingStoredFor(t *testing.T, e *env, actor uuid.UUID) {
	t.Helper()
	var memberships, rooms int64
	if err := e.db.Table("room_members").Where("actor_id = ?", actor).Count(&memberships).Error; err != nil {
		t.Fatalf("counting memberships: %v", err)
	}
	if err := e.db.Table("rooms").Where("dm_key LIKE ?", "%"+actor.String()+"%").Count(&rooms).Error; err != nil {
		t.Fatalf("counting rooms: %v", err)
	}
	if memberships != 0 || rooms != 0 {
		t.Errorf("%d membership(s) and %d direct room(s) for %s, want none", memberships, rooms, actor)
	}
}
