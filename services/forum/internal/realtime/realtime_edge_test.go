package realtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
)

func TestFramesThatAreNotValidAreAnsweredNotDropped(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	ctx := context.Background()
	for _, raw := range []string{`not json`, `[]`, `{}`, `{"type":""}`, `{"topic":"x"}`} {
		if err := ws.Write(ctx, websocket.MessageText, []byte(raw)); err != nil {
			t.Fatalf("writing %q: %v", raw, err)
		}
		got := expect(t, ws, "error")
		if code := got["data"].(map[string]any)["code"]; code != "bad_frame" {
			t.Errorf("%q answered %v, want bad_frame", raw, got)
		}
	}

	// And the socket survives all of that.
	send(t, ws, map[string]string{"type": "ping", "ref": "alive"})
	if got := expect(t, ws, "pong"); got["ref"] != "alive" {
		t.Errorf("pong = %v", got)
	}
}

func TestBinaryFramesCloseTheSocket(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	if err := ws.Write(context.Background(), websocket.MessageBinary, []byte{0x00, 0x01}); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if got := closeCode(t, ws); got != websocket.StatusUnsupportedData {
		t.Errorf("closed with %d, want %d (unsupported data)", got, websocket.StatusUnsupportedData)
	}
}

// A frame larger than the read limit ends the connection rather than being
// buffered.
func TestOversizedFramesCloseTheSocket(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	big := `{"type":"subscribe","topic":"` + strings.Repeat("x", maxFrameBytes) + `"}`
	_ = ws.Write(context.Background(), websocket.MessageText, []byte(big))
	if got := closeCode(t, ws); got != websocket.StatusMessageTooBig {
		t.Errorf("closed with %d, want %d (message too big)", got, websocket.StatusMessageTooBig)
	}
}

// One socket is one actor; nothing a person does arrives faster than the
// limit, and a script that does is told to slow down rather than served.
func TestFramesAreRateLimitedPerSocket(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	const sent = 60
	for range sent {
		send(t, ws, map[string]string{"type": "ping"})
	}
	send(t, ws, map[string]string{"type": "ping", "ref": "last"})

	pongs, limited := 0, 0
	for i := 0; i < sent+1; i++ {
		switch frame := read(t, ws); frame["type"] {
		case "pong":
			pongs++
		case "error":
			if frame["data"].(map[string]any)["code"] != "rate_limited" {
				t.Fatalf("unexpected error frame %v", frame)
			}
			limited++
		}
	}
	if limited == 0 {
		t.Errorf("%d immediate frames were all served (%d pongs); the per-socket limit is not applied", sent+1, pongs)
	}
	if pongs == 0 {
		t.Error("every frame was refused; the limit must allow a burst")
	}
}

// A client that sends both the header and the auth frame should not be
// punished for it.
func TestRedundantAuthFrameIsIgnored(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	send(t, ws, map[string]string{"type": "auth", "token": "ngp_alice"})
	send(t, ws, map[string]string{"type": "ping", "ref": "after"})
	// The pong is the next frame: the auth frame produced no reply at all.
	if got := read(t, ws); got["type"] != "pong" || got["ref"] != "after" {
		t.Errorf("after a redundant auth frame the next frame was %v", got)
	}
}

func TestMalformedAuthorizationHeaderIsRefused(t *testing.T) {
	f := newFixture(t)

	_, resp, err := websocket.Dial(context.Background(), f.url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Basic dXNlcjpwYXNz"}},
	})
	if err == nil {
		t.Fatal("the upgrade succeeded with a non-Bearer header")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("response = %v, want 401", resp)
	}
}

// The first-frame handshake is bounded: a socket that never authenticates
// does not get to sit there holding a connection.
func TestFirstFrameAuthWhileAuthIsDown(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")
	f.auth.SetDown(true)

	ws := f.dial(t, "")
	send(t, ws, map[string]string{"type": "auth", "token": "ngp_alice"})
	// An outage, not a bad token: the client is told to come back, not to
	// sign in again.
	if got := closeCode(t, ws); got != websocket.StatusTryAgainLater {
		t.Errorf("closed with %d, want %d (try again later)", got, websocket.StatusTryAgainLater)
	}
}

func TestSocketWithNoFrameHandlerRejectsFrames(t *testing.T) {
	f := newFixture(t)
	f.srv.OnFrame = nil
	f.auth.Issue("ngp_alice")
	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")

	send(t, ws, map[string]string{"type": "anything", "ref": "r"})
	got := expect(t, ws, "error")
	if got["ref"] != "r" || got["data"].(map[string]any)["code"] != "unknown_type" {
		t.Errorf("answered %v", got)
	}
}

// The lifecycle hooks are how a service attaches meaning to a socket; each
// must fire exactly when it says.
func TestLifecycleHooks(t *testing.T) {
	f := newFixture(t)
	alice := f.auth.Issue("ngp_alice")

	var opened, heartbeats, closed atomic.Int32
	closedFor := make(chan authn.Identity, 1)
	f.srv.OnOpen = func(_ context.Context, c *Conn) error {
		opened.Add(1)
		if c.ID == "" {
			t.Error("a connection must have an ID by the time OnOpen runs")
		}
		return nil
	}
	f.srv.OnHeartbeat = func(context.Context, *Conn) { heartbeats.Add(1) }
	f.srv.OnClose = func(c *Conn) {
		closed.Add(1)
		closedFor <- c.Identity
	}

	ws := f.dial(t, "ngp_alice")
	expect(t, ws, "ready")
	if opened.Load() != 1 {
		t.Fatalf("OnOpen ran %d times before ready, want 1", opened.Load())
	}
	if closed.Load() != 0 {
		t.Fatal("OnClose ran while the socket was open")
	}

	// The first heartbeat fires as soon as the socket is up, so presence does
	// not wait a full interval to be recorded.
	deadline := time.Now().Add(2 * time.Second)
	for heartbeats.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if heartbeats.Load() == 0 {
		t.Error("OnHeartbeat did not run when the socket opened")
	}

	_ = ws.Close(websocket.StatusNormalClosure, "")
	select {
	case who := <-closedFor:
		if who.ID != alice.ID {
			t.Errorf("OnClose ran for %s, want %s", who.ID, alice.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose did not run after the client closed")
	}
}

// If the session cannot be set up, the socket is closed rather than left
// open in a half-initialised state - and OnClose, which undoes OnOpen, does
// not run for a session that never opened.
func TestFailingOnOpenClosesTheSocket(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")

	var closed atomic.Int32
	f.srv.OnOpen = func(context.Context, *Conn) error { return errors.New("database is down") }
	f.srv.OnClose = func(*Conn) { closed.Add(1) }

	ws := f.dial(t, "ngp_alice")
	if got := closeCode(t, ws); got != websocket.StatusInternalError {
		t.Errorf("closed with %d, want %d (internal error)", got, websocket.StatusInternalError)
	}
	time.Sleep(50 * time.Millisecond)
	if closed.Load() != 0 {
		t.Error("OnClose ran for a session whose OnOpen failed")
	}
}

// A browser sends an Origin header, and a page on another site must not be
// able to open a socket here unless that site is on the allowlist.
func TestOriginCheck(t *testing.T) {
	f := newFixture(t)
	f.srv.OriginPatterns = []string{"app.example.com"}
	f.auth.Issue("ngp_alice")

	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		header := http.Header{"Authorization": {"Bearer ngp_alice"}}
		if origin != "" {
			header.Set("Origin", origin)
		}
		return websocket.Dial(context.Background(), f.url, &websocket.DialOptions{HTTPHeader: header})
	}

	if _, resp, err := dial("https://evil.example"); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a foreign origin: err = %v, response = %v; want 403", err, resp)
	}
	for _, origin := range []string{"https://app.example.com", ""} {
		ws, _, err := dial(origin)
		if err != nil {
			t.Errorf("origin %q was refused: %v", origin, err)
			continue
		}
		_ = ws.CloseNow()
	}
}

// A plain GET to the socket endpoint is not an upgrade, and is told so.
func TestPlainHTTPRequestIsNotUpgraded(t *testing.T) {
	f := newFixture(t)
	f.auth.Issue("ngp_alice")

	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.Header.Set("Authorization", "Bearer ngp_alice")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)

	if rec.Code < 400 || rec.Code >= 500 {
		t.Errorf("status = %d, want a 4xx refusing the non-upgrade request", rec.Code)
	}
}

// ---- hub ------------------------------------------------------------------

// rawHub is a started hub together with the Redis client behind it, for tests
// that publish things the hub's own API would never produce.
func rawHub(t *testing.T) (*Hub, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	return NewHub(rdb, "test:raw"), rdb
}

func recv(t *testing.T, c *Conn) string {
	t.Helper()
	select {
	case frame := <-c.send:
		return string(frame)
	case <-time.After(3 * time.Second):
		t.Fatal("no frame was delivered")
		return ""
	}
}

// Anything on the channel that is not an envelope is dropped, and the hub
// carries on delivering what follows.
func TestMalformedEnvelopesAreSkipped(t *testing.T) {
	hub, rdb := rawHub(t)
	ctx := context.Background()
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	c := newConn(nil, authn.Identity{}, "")
	hub.Subscribe(c, "t")

	if err := rdb.Publish(ctx, "test:raw", "this is not an envelope").Err(); err != nil {
		t.Fatalf("publishing garbage: %v", err)
	}
	if err := hub.Publish(ctx, "t", "after", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got := recv(t, c); !strings.Contains(got, `"type":"after"`) {
		t.Errorf("delivered %s, want the event that followed the garbage", got)
	}
}

// The tap sees every frame, once per topic it was addressed to, before any
// connection does.
func TestTapSeesFramesBeforeDelivery(t *testing.T) {
	hub, _ := rawHub(t)
	c := newConn(nil, authn.Identity{}, "")

	var tapped []string
	hub.Tap = func(topic string, frame []byte) {
		tapped = append(tapped, topic)
		// Subscribing from inside the tap takes effect for this very frame:
		// that ordering is what lets a join event reach the one who joined.
		if topic == "b" {
			hub.Subscribe(c, "b")
		}
	}
	ctx := context.Background()
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := hub.PublishTo(ctx, []string{"a", "b"}, "joined", nil); err != nil {
		t.Fatalf("PublishTo: %v", err)
	}
	if got := recv(t, c); !strings.Contains(got, `"type":"joined"`) {
		t.Errorf("delivered %s", got)
	}
	if strings.Join(tapped, ",") != "a,b" {
		t.Errorf("tap saw %v, want each topic once, in order", tapped)
	}
}

func TestUnsubscribeStopsDelivery(t *testing.T) {
	hub, _ := rawHub(t)
	ctx := context.Background()
	if err := hub.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	c := newConn(nil, authn.Identity{}, "")
	hub.Subscribe(c, "gone")
	hub.Subscribe(c, "kept")

	if !hub.IsSubscribed(c, "gone") {
		t.Fatal("IsSubscribed = false right after Subscribe")
	}
	hub.Unsubscribe(c, "gone")
	if hub.IsSubscribed(c, "gone") || !hub.IsSubscribed(c, "kept") {
		t.Fatal("Unsubscribe removed the wrong subscription")
	}
	if got := hub.Topics(c); len(got) != 1 || got[0] != "kept" {
		t.Errorf("Topics = %v, want [kept]", got)
	}
	// Unsubscribing from something never subscribed to is harmless.
	hub.Unsubscribe(c, "never")

	_ = hub.Publish(ctx, "gone", "missed", nil)
	_ = hub.Publish(ctx, "kept", "seen", nil)
	if got := recv(t, c); !strings.Contains(got, `"type":"seen"`) {
		t.Errorf("delivered %s; an event for an unsubscribed topic arrived", got)
	}
}

func TestPublishToNoTopicsIsANoOp(t *testing.T) {
	hub, _ := rawHub(t)
	// Not started, and never touches Redis: there is nobody to tell.
	if err := hub.PublishTo(context.Background(), nil, "presence", nil); err != nil {
		t.Errorf("PublishTo with no topics = %v, want nil", err)
	}
}

// An event that cannot be encoded is an error to the caller, not a panic and
// not a silently empty frame.
func TestPublishRejectsUnencodableData(t *testing.T) {
	hub, _ := rawHub(t)
	if err := hub.Publish(context.Background(), "t", "bad", make(chan int)); err == nil {
		t.Error("Publish accepted data that cannot be encoded as JSON")
	}
}

// With Redis gone, Publish reports it and Emit swallows it: the write the
// event describes has already committed, and losing the push must not turn
// that into a failure.
func TestRedisOutage(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	hub := NewHub(rdb, "test:down")
	mr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := hub.Start(ctx); err == nil {
		t.Error("Start succeeded with Redis unreachable")
	}
	if err := hub.Publish(ctx, "t", "lost", nil); err == nil {
		t.Error("Publish succeeded with Redis unreachable")
	}
	hub.Emit(ctx, "t", "lost", nil) // must not panic
}

func TestSendAfterCloseIsDropped(t *testing.T) {
	c := newConn(nil, authn.Identity{}, "")
	c.Close(websocket.StatusNormalClosure, "bye")
	// The first close wins; a later one does not overwrite the reason.
	c.Close(websocket.StatusInternalError, "ignored")
	if c.closeCode != websocket.StatusNormalClosure || c.closeReason != "bye" {
		t.Errorf("close = %d %q, want the first one", c.closeCode, c.closeReason)
	}

	c.SendError("r", "code", "message")
	c.SendFrame(Frame{Type: "bad", Data: make(chan int)}) // unencodable: logged, not queued
	if len(c.send) > 1 {
		t.Errorf("%d frames queued on a closed connection", len(c.send))
	}
}
