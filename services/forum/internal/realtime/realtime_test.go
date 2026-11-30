package realtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn/authntest"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
)

// fixture is a started hub and a socket server on a real listener.
type fixture struct {
	hub  *Hub
	auth *authntest.Fake
	srv  *Server
	url  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	hub := NewHub(rdb, "test:events")
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("starting hub: %v", err)
	}

	f := &fixture{hub: hub, auth: authntest.New()}
	f.srv = &Server{
		Hub:           hub,
		Verifier:      f.auth,
		ReverifyEvery: time.Hour,
		// Short, so a test that asks for a catch-up need not wait for one.
		CatchUpSpread: 20 * time.Millisecond,
		// Subscribes to whatever topic the client names, which is all these
		// tests need a frame handler to do.
		OnFrame: func(_ context.Context, c *Conn, _, ref string, raw []byte) {
			var frame struct {
				Topic string `json:"topic"`
			}
			_ = json.Unmarshal(raw, &frame)
			hub.Subscribe(c, frame.Topic)
			c.SendFrame(Frame{Type: "subscribed", Ref: ref, Topic: frame.Topic})
		},
	}

	ts := httptest.NewServer(f.srv)
	t.Cleanup(ts.Close)
	f.url = "ws" + strings.TrimPrefix(ts.URL, "http")
	return f
}

func (f *fixture) dial(t *testing.T, token string) *websocket.Conn {
	t.Helper()

	var opts *websocket.DialOptions
	if token != "" {
		opts = &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ws, _, err := websocket.Dial(ctx, f.url, opts)
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func send(t *testing.T, ws *websocket.Conn, frame any) {
	t.Helper()
	b, _ := json.Marshal(frame)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("writing frame: %v", err)
	}
}

// read returns the next frame, failing the test if none arrives in time.
func read(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("reading frame: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("frame is not JSON: %s", data)
	}
	return frame
}

// expect reads frames until one of the wanted type arrives.
func expect(t *testing.T, ws *websocket.Conn, frameType string) map[string]any {
	t.Helper()
	for range 10 {
		if frame := read(t, ws); frame["type"] == frameType {
			return frame
		}
	}
	t.Fatalf("no %q frame arrived", frameType)
	return nil
}

// closeCode reads until the socket closes and returns the code it closed with.
func closeCode(t *testing.T, ws *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func TestHeaderAuthOpensAReadySocket(t *testing.T) {
	f := newFixture(t)
	alice := f.auth.Issue("ngp_alice")

	ws := f.dial(t, "ngp_alice")
	ready := expect(t, ws, "ready")
	if got := ready["data"].(map[string]any)["actor_id"]; got != alice.ID.String() {
		t.Errorf("ready named %v, want %s", got, alice.ID)
	}
}

func TestHeaderAuthIsRefusedOverHTTP(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_held")
	f.auth.Suspend("ngp_held")

	cases := []struct {
		name, token string
		down        bool
		want        int
	}{
		{"unknown token", "ngp_nobody", false, http.StatusUnauthorized},
		{"suspended token", "ngp_held", false, http.StatusForbidden},
		{"auth down", "ngp_held", true, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.auth.SetDown(tc.down)
			defer f.auth.SetDown(false)

			_, resp, err := websocket.Dial(context.Background(), f.url, &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": {"Bearer " + tc.token}},
			})
			if err == nil {
				t.Fatal("the upgrade succeeded; want it refused")
			}
			if resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("response = %v, want status %d", resp, tc.want)
			}
		})
	}
}

// A browser cannot set a header on the upgrade, so the token rides in the
// first frame.
func TestFirstFrameAuth(t *testing.T) {
	f := newFixture(t)
	alice := f.auth.Issue("ngp_alice")

	ws := f.dial(t, "")
	send(t, ws, map[string]string{"type": "auth", "token": "ngp_alice"})
	ready := expect(t, ws, "ready")
	if got := ready["data"].(map[string]any)["actor_id"]; got != alice.ID.String() {
		t.Errorf("ready named %v, want %s", got, alice.ID)
	}
}

func TestFirstFrameAuthRefusals(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_held")
	f.auth.Suspend("ngp_held")

	cases := []struct {
		name  string
		frame any
		want  websocket.StatusCode
	}{
		{"unknown token", map[string]string{"type": "auth", "token": "ngp_nobody"}, CloseInvalidToken},
		{"suspended token", map[string]string{"type": "auth", "token": "ngp_held"}, CloseTokenSuspended},
		{"not an auth frame", map[string]string{"type": "subscribe", "topic": "x"}, CloseInvalidToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := f.dial(t, "")
			send(t, ws, tc.frame)
			if got := closeCode(t, ws); got != tc.want {
				t.Fatalf("closed with %d, want %d", got, tc.want)
			}
		})
	}
}

func TestPublishReachesOnlySubscribers(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	f.auth.Issue("ngp_bob")

	alice, bob := f.dial(t, "ngp_alice"), f.dial(t, "ngp_bob")
	send(t, alice, map[string]string{"type": "subscribe", "topic": "thread:1", "ref": "a"})
	send(t, bob, map[string]string{"type": "subscribe", "topic": "thread:2", "ref": "b"})
	if got := expect(t, alice, "subscribed")["ref"]; got != "a" {
		t.Errorf("ack ref = %v, want the ref the client sent", got)
	}
	expect(t, bob, "subscribed")

	if err := f.hub.Publish(context.Background(), "thread:1", "post.created", map[string]int{"id": 7}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	// A second event on bob's topic, so that if the first leaked to him it
	// would arrive ahead of this one and fail the check below.
	if err := f.hub.Publish(context.Background(), "thread:2", "post.created", map[string]int{"id": 8}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	got := expect(t, alice, "post.created")
	if got["topic"] != "thread:1" || got["data"].(map[string]any)["id"] != float64(7) {
		t.Errorf("alice received %v", got)
	}
	if got := expect(t, bob, "post.created"); got["data"].(map[string]any)["id"] != float64(8) {
		t.Errorf("bob received %v; an event for another topic leaked to him", got)
	}
}

// An event about a person goes to every topic they are in. A socket on
// several of those topics must still be told once.
func TestPublishToDeliversOncePerConnection(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")

	ws := f.dial(t, "ngp_alice")
	for _, topic := range []string{"room:1", "room:2"} {
		send(t, ws, map[string]string{"type": "subscribe", "topic": topic})
		expect(t, ws, "subscribed")
	}

	ctx := context.Background()
	if err := f.hub.PublishTo(ctx, []string{"room:1", "room:2", "room:3"}, "presence", map[string]bool{"online": true}); err != nil {
		t.Fatalf("PublishTo: %v", err)
	}
	if err := f.hub.Publish(ctx, "room:1", "marker", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if got := read(t, ws); got["type"] != "presence" {
		t.Fatalf("first frame = %v, want the presence event", got)
	}
	// Had the presence event been delivered per topic, a second copy would
	// arrive here instead of the marker.
	if got := read(t, ws); got["type"] != "marker" {
		t.Fatalf("second frame = %v, want the marker; the presence event was duplicated", got)
	}
}

// The reason sockets re-verify: a token revoked after the socket opened must
// not keep its connection.
func TestRevokedTokenIsDisconnected(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(*authntest.Fake)
		want   websocket.StatusCode
	}{
		{"suspended", func(a *authntest.Fake) { a.Suspend("ngp_alice") }, CloseTokenSuspended},
		{"deleted", func(a *authntest.Fake) { a.Delete("ngp_alice") }, CloseInvalidToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.srv.ReverifyEvery = 20 * time.Millisecond
			f.auth.Issue("ngp_alice")

			ws := f.dial(t, "ngp_alice")
			expect(t, ws, "ready")

			tc.revoke(f.auth)
			if got := closeCode(t, ws); got != tc.want {
				t.Fatalf("closed with %d, want %d", got, tc.want)
			}
		})
	}
}

// An auth outage is not a revocation: the socket survives a missed check, and
// is only closed once auth has been unreachable for several in a row.
func TestAuthOutageIsToleratedBriefly(t *testing.T) {
	f := newFixture(t)
	f.srv.ReverifyEvery = 50 * time.Millisecond
	f.auth.Issue("ngp_alice")

	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	f.auth.SetDown(true)
	time.Sleep(70 * time.Millisecond) // one failed check
	f.auth.SetDown(false)
	time.Sleep(70 * time.Millisecond) // a good one resets the count

	send(t, ws, map[string]string{"type": "ping", "ref": "still-here"})
	if got := expect(t, ws, "pong")["ref"]; got != "still-here" {
		t.Fatalf("pong ref = %v", got)
	}

	f.auth.SetDown(true)
	if got := closeCode(t, ws); got != websocket.StatusTryAgainLater {
		t.Fatalf("closed with %d, want %d (try again later)", got, websocket.StatusTryAgainLater)
	}
}

func TestSlowConsumerIsDisconnectedNotBuffered(t *testing.T) {
	c := newConn(nil, authn.Identity{}, "")

	for range sendQueue {
		c.Send([]byte(`{}`))
	}
	select {
	case <-c.closed:
		t.Fatal("closed before the queue was full")
	default:
	}

	c.Send([]byte(`{}`)) // one more than fits
	select {
	case <-c.closed:
	default:
		t.Fatal("a full queue must close the connection")
	}
	if c.closeCode != websocket.StatusPolicyViolation {
		t.Errorf("close code = %d, want policy violation", c.closeCode)
	}
	if len(c.send) != sendQueue {
		t.Errorf("queue holds %d frames, want it capped at %d", len(c.send), sendQueue)
	}
}

func TestRemoveClearsEverySubscription(t *testing.T) {
	hub := NewHub(nil, "unused")
	c := newConn(nil, authn.Identity{}, "")

	hub.Subscribe(c, "a")
	hub.Subscribe(c, "b")
	if got := hub.TopicCount(c); got != 2 {
		t.Fatalf("TopicCount = %d, want 2", got)
	}

	hub.Remove(c)
	if hub.TopicCount(c) != 0 || len(hub.Conns("a")) != 0 || len(hub.topics) != 0 {
		t.Errorf("subscriptions survived Remove: topics=%v", hub.topics)
	}
}
