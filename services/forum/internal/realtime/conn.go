package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

// Application close codes, in the range RFC 6455 reserves for them. They
// mirror the HTTP statuses the REST API gives for the same conditions, so a
// client can tell "sign in again" from "you are on hold" from "try later".
const (
	CloseInvalidToken   websocket.StatusCode = 4401
	CloseTokenSuspended websocket.StatusCode = 4403
)

const (
	// sendQueue is how many frames may wait for one socket. A consumer that
	// falls this far behind is disconnected rather than allowed to grow the
	// heap: the hub must never block on, or buffer without bound for, one
	// slow client.
	sendQueue = 256

	// maxFrameBytes caps an inbound frame.
	maxFrameBytes = 32 << 10

	writeTimeout     = 10 * time.Second
	handshakeTimeout = 5 * time.Second
	pingInterval     = 25 * time.Second

	// maxReverifyFailures is how many consecutive times auth may fail to
	// answer before a socket is closed. An outage is not a revocation, so one
	// missed check does not drop anyone - but a socket cannot stay open
	// indefinitely on a token nobody can vouch for.
	maxReverifyFailures = 3

	// defaultCatchUpSpread is Server.CatchUpSpread when it is unset.
	defaultCatchUpSpread = 5 * time.Second
)

// Conn is one authenticated WebSocket.
type Conn struct {
	// ID is unique to this connection, so one actor's several sockets can be
	// told apart.
	ID string

	// Identity is the actor the socket was opened by.
	Identity authn.Identity

	// hash is the digest of the token, kept to re-verify with. The plaintext
	// is dropped as soon as it has been hashed.
	hash string

	ws   *websocket.Conn
	send chan []byte

	// topics is the set of subscriptions, guarded by Hub.mu.
	topics map[string]struct{}

	// catchUp asks the keepalive loop to re-verify the token now rather than
	// on its schedule; see Hub.ReverifyAll. Buffered by one, so a request
	// made while another is pending is absorbed by it.
	catchUp chan struct{}

	closeOnce   sync.Once
	closed      chan struct{}
	closeCode   websocket.StatusCode
	closeReason string
}

func newConn(ws *websocket.Conn, identity authn.Identity, hash string) *Conn {
	return &Conn{
		ID:       uuid.NewString(),
		Identity: identity,
		hash:     hash,
		ws:       ws,
		send:     make(chan []byte, sendQueue),
		topics:   make(map[string]struct{}),
		catchUp:  make(chan struct{}, 1),
		closed:   make(chan struct{}),
	}
}

// requestReverify asks for the token to be checked again soon. It never
// blocks.
func (c *Conn) requestReverify() {
	select {
	case c.catchUp <- struct{}{}:
	default:
	}
}

// Send queues an encoded frame. It never blocks: a full queue closes the
// connection instead.
func (c *Conn) Send(frame []byte) {
	select {
	case c.send <- frame:
	case <-c.closed:
	default:
		c.Close(websocket.StatusPolicyViolation, "client is not keeping up")
	}
}

// SendFrame encodes and queues a frame.
func (c *Conn) SendFrame(f Frame) {
	b, err := json.Marshal(f)
	if err != nil {
		log.Printf("realtime: encoding %s frame: %v", f.Type, err)
		return
	}
	c.Send(b)
}

// SendError queues an error frame answering the client frame named by ref.
func (c *Conn) SendError(ref, code, message string) {
	c.SendFrame(Frame{Type: "error", Ref: ref, Data: map[string]string{"code": code, "message": message}})
}

// Close ends the connection with the given close code. Safe to call from any
// goroutine, any number of times; the first call wins.
func (c *Conn) Close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.closeCode, c.closeReason = code, reason
		close(c.closed)
	})
}

// Server upgrades HTTP requests to authenticated sockets and runs them.
type Server struct {
	Hub      *Hub
	Verifier authn.Verifier

	// OriginPatterns lists the origins allowed to open a socket from a
	// browser, as host patterns. A request with no Origin header, or one
	// matching the request's own host, is always allowed.
	OriginPatterns []string

	// ReverifyEvery is how often an open socket's token is checked again.
	// A socket outlives the request that authenticated it, so without this a
	// revoked token would keep its connection for as long as it stayed open.
	//
	// When auth's token events are being consumed (internal/events) a socket
	// is normally dropped by Hub.Disconnect within moments instead, and this
	// becomes the backstop for an event that never arrived.
	ReverifyEvery time.Duration

	// CatchUpSpread bounds the random delay before a socket re-verifies when
	// Hub.ReverifyAll asks it to. Spread out, a replica holding many sockets
	// asks auth about them over a few seconds rather than all in the same
	// instant. Zero means five seconds.
	CatchUpSpread time.Duration

	// OnOpen runs once the socket is authenticated, before any frame is read.
	// Returning an error closes it.
	OnOpen func(ctx context.Context, c *Conn) error
	// OnFrame handles one client frame. raw is the whole frame.
	OnFrame func(ctx context.Context, c *Conn, frameType, ref string, raw []byte)
	// OnHeartbeat runs on every ping interval while the socket is open.
	OnHeartbeat func(ctx context.Context, c *Conn)
	// OnClose runs once after the socket has closed.
	OnClose func(c *Conn)
}

// ServeHTTP authenticates, upgrades and then serves the socket until it
// closes.
//
// A token may arrive two ways. A non-browser client sends the usual
// Authorization header on the upgrade request and is refused with an ordinary
// HTTP status if it is bad. A browser cannot set headers on a WebSocket, so
// it connects bare and sends {"type":"auth","token":"..."} as its first frame.
// The token is never accepted as a query parameter: URLs end up in access
// logs, proxy logs and browser history.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var (
		identity authn.Identity
		hash     string
		authed   bool
	)
	if header := r.Header.Get("Authorization"); header != "" {
		token, ok := authn.BearerToken(header)
		if !ok {
			authn.WriteError(w, authn.ErrInvalidToken)
			return
		}
		hash = authn.HashToken(token)
		var err error
		if identity, err = s.Verifier.VerifyHash(r.Context(), hash); err != nil {
			authn.WriteError(w, err)
			return
		}
		authed = true
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.OriginPatterns})
	if err != nil {
		// Accept has already written the refusal.
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(maxFrameBytes)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if !authed {
		if identity, hash, err = s.handshake(ctx, ws); err != nil {
			code, reason := closeFor(err)
			_ = ws.Close(code, reason)
			return
		}
	}

	c := newConn(ws, identity, hash)
	s.Hub.track(c)
	defer s.Hub.Remove(c)

	// Queued before OnOpen, not after. OnOpen subscribes the connection, and
	// from that moment a published event can be queued for it; "ready" has to
	// already be at the head of the queue for it to be the first frame a
	// client sees, which is what lets a client treat everything before it as
	// a protocol error.
	c.SendFrame(Frame{Type: "ready", Data: map[string]string{"actor_id": identity.ID.String()}})

	if s.OnOpen != nil {
		if err := s.OnOpen(ctx, c); err != nil {
			log.Printf("realtime: opening session for %s: %v", identity.ID, err)
			_ = ws.Close(websocket.StatusInternalError, "could not open session")
			metrics.WebSocketDisconnects.WithLabelValues(strconv.Itoa(int(websocket.StatusInternalError))).Inc()
			return
		}
	}
	if s.OnClose != nil {
		defer s.OnClose(c)
	}

	writerDone := make(chan struct{})
	keepaliveDone := make(chan struct{})
	go func() { defer close(writerDone); s.writeLoop(ctx, c) }()
	go func() { defer close(keepaliveDone); s.keepalive(ctx, c) }()

	s.readLoop(ctx, c)

	// The reader has returned: the peer is gone, or this side decided to
	// close. Mark the connection closed (a no-op if it already carries a
	// close code) and let the writer finish before anything is cancelled.
	//
	// The order matters. The writer is what sends the close frame, and it
	// learns of the close from c.closed. Cancelling first would make its
	// context ready at the same moment, and it would pick between the two at
	// random - so a reader-side close, such as refusing a binary frame, would
	// reach the client as its close code only some of the time and as a bare
	// dropped connection the rest.
	c.Close(websocket.StatusNormalClosure, "")
	<-writerDone
	cancel()
	<-keepaliveDone

	// Read only now: Close has returned, so whichever call set the code has
	// finished setting it.
	metrics.WebSocketDisconnects.WithLabelValues(strconv.Itoa(int(c.closeCode))).Inc()
}

// handshake waits for the first frame to carry the token.
func (s *Server) handshake(ctx context.Context, ws *websocket.Conn) (authn.Identity, string, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	_, data, err := ws.Read(ctx)
	if err != nil {
		return authn.Identity{}, "", authn.ErrInvalidToken
	}
	var frame struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.Type != "auth" || frame.Token == "" {
		return authn.Identity{}, "", authn.ErrInvalidToken
	}

	hash := authn.HashToken(frame.Token)
	identity, err := s.Verifier.VerifyHash(ctx, hash)
	return identity, hash, err
}

// closeFor maps a verify failure to the close code a client sees.
func closeFor(err error) (websocket.StatusCode, string) {
	switch {
	case errors.Is(err, authn.ErrInvalidToken):
		return CloseInvalidToken, "a valid API token is required"
	case errors.Is(err, authn.ErrTokenSuspended):
		return CloseTokenSuspended, "this token is suspended or revoked"
	default:
		return websocket.StatusTryAgainLater, "authentication service unavailable"
	}
}

func (s *Server) readLoop(ctx context.Context, c *Conn) {
	// Generous for a person typing, tight for a script: a socket is one
	// authenticated actor, and nothing a client legitimately sends arrives
	// faster than this.
	limiter := rate.NewLimiter(10, 20)

	for {
		msgType, data, err := c.ws.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			c.Close(websocket.StatusUnsupportedData, "frames must be JSON text")
			return
		}

		var head struct {
			Type string `json:"type"`
			Ref  string `json:"ref"`
		}
		if json.Unmarshal(data, &head) != nil || head.Type == "" {
			c.SendError("", "bad_frame", `frames must be JSON objects with a "type"`)
			continue
		}
		if !limiter.Allow() {
			c.SendError(head.Ref, "rate_limited", "slow down")
			continue
		}

		switch head.Type {
		case "ping":
			c.SendFrame(Frame{Type: "pong", Ref: head.Ref})
		case "auth":
			// Already authenticated; a client that sends both the header and
			// the frame should not be punished for it.
		default:
			if s.OnFrame != nil {
				s.OnFrame(ctx, c, head.Type, head.Ref, data)
			} else {
				c.SendError(head.Ref, "unknown_type", "unknown frame type")
			}
		}
	}
}

func (s *Server) writeLoop(ctx context.Context, c *Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			// Close performs the closing handshake, which is also what makes
			// the blocked reader return.
			_ = c.ws.Close(c.closeCode, c.closeReason)
			return
		case frame := <-c.send:
			writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Write(writeCtx, websocket.MessageText, frame)
			cancel()
			if err != nil {
				c.Close(websocket.StatusGoingAway, "write failed")
				_ = c.ws.CloseNow()
				return
			}
		}
	}
}

// keepalive pings the peer, runs the heartbeat hook, and re-verifies the
// token.
func (s *Server) keepalive(ctx context.Context, c *Conn) {
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()

	reverifyEvery := s.ReverifyEvery
	if reverifyEvery <= 0 {
		reverifyEvery = 30 * time.Second
	}
	reverify := time.NewTicker(reverifyEvery)
	defer reverify.Stop()

	// catchUp fires a requested re-verify once its random delay is over. It
	// is nil, and so never ready, while no request is pending.
	var catchUp <-chan time.Time

	if s.OnHeartbeat != nil {
		s.OnHeartbeat(ctx, c)
	}

	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			return

		case <-ping.C:
			pingCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Ping(pingCtx)
			cancel()
			if err != nil {
				c.Close(websocket.StatusGoingAway, "ping timed out")
				_ = c.ws.CloseNow()
				return
			}
			if s.OnHeartbeat != nil {
				s.OnHeartbeat(ctx, c)
			}

		case <-c.catchUp:
			if catchUp == nil {
				catchUp = time.After(s.catchUpDelay())
			}
		case <-catchUp:
			catchUp = nil
			if !s.reverify(ctx, c, &failures) {
				return
			}

		case <-reverify.C:
			if !s.reverify(ctx, c, &failures) {
				return
			}
		}
	}
}

// reverify checks the socket's token with auth again, and closes the socket
// if auth now refuses it - or has failed to answer too many times in a row,
// counted in failures. It reports whether the socket is still open.
func (s *Server) reverify(ctx context.Context, c *Conn, failures *int) bool {
	_, err := s.Verifier.VerifyHash(ctx, c.hash)
	switch {
	case err == nil:
		*failures = 0
		return true
	case errors.Is(err, authn.ErrInvalidToken), errors.Is(err, authn.ErrTokenSuspended):
		code, reason := closeFor(err)
		c.Close(code, reason)
		return false
	case ctx.Err() != nil:
		return false
	default:
		*failures++
		if *failures >= maxReverifyFailures {
			code, reason := closeFor(err)
			c.Close(code, reason)
			return false
		}
		return true
	}
}

// catchUpDelay picks how long a socket waits before a requested re-verify.
func (s *Server) catchUpDelay() time.Duration {
	spread := s.CatchUpSpread
	if spread <= 0 {
		spread = defaultCatchUpSpread
	}
	return rand.N(spread)
}
