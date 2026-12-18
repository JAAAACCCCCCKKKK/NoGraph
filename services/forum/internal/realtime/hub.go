// Package realtime is the WebSocket layer: a topic hub that fans events out
// through Redis, and the per-connection plumbing around it.
//
// Fan-out goes through Redis pub/sub rather than an in-process map alone, so
// that a write handled by one replica reaches a socket held by another. Every
// replica subscribes to one channel and delivers to its own sockets; a publish
// is therefore one round trip however many replicas exist, and replicas stay
// stateless and interchangeable.
package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Frame is one message on the wire, in either direction.
type Frame struct {
	// Type names the event, e.g. "post.created".
	Type string `json:"type"`
	// Topic is the topic the event was published to, when it came from one.
	Topic string `json:"topic,omitempty"`
	// Ref echoes the "ref" of the client frame this one answers, so a client
	// can match an ack or an error to what it sent.
	Ref string `json:"ref,omitempty"`
	// Data is the event payload.
	Data any `json:"data,omitempty"`
}

// envelope is what travels through Redis: the encoded frame and the topics
// that decide who receives it.
type envelope struct {
	Topics []string        `json:"topics"`
	Frame  json.RawMessage `json:"frame"`
}

// Hub routes published frames to the connections subscribed to their topic.
type Hub struct {
	rdb     redis.UniversalClient
	channel string

	// Tap, when set, sees every frame on every replica before it is
	// delivered. It is how a service reacts to its own events cluster-wide -
	// for instance subscribing an actor's sockets to a room they just joined,
	// whichever replica those sockets are on. Set it before Start.
	Tap func(topic string, frame []byte)

	mu     sync.RWMutex
	topics map[string]map[*Conn]struct{}
	// actors indexes every open connection on this replica by the token that
	// opened it, subscribed to anything or not, so that Disconnect can find
	// them.
	actors map[uuid.UUID]map[*Conn]struct{}
}

// NewHub builds a hub that fans out through the named Redis channel. Two
// services sharing one Redis must use different channels.
func NewHub(rdb redis.UniversalClient, channel string) *Hub {
	return &Hub{
		rdb:     rdb,
		channel: channel,
		topics:  make(map[string]map[*Conn]struct{}),
		actors:  make(map[uuid.UUID]map[*Conn]struct{}),
	}
}

// Start subscribes to Redis and begins delivering in the background until ctx
// is cancelled. It returns once the subscription is confirmed, so nothing
// published after Start returns can be missed.
//
// go-redis re-subscribes on its own after a dropped connection; events
// published while it was down are lost, which is the delivery guarantee of a
// socket anyway - clients re-fetch over REST after a reconnect.
func (h *Hub) Start(ctx context.Context) error {
	sub := h.rdb.Subscribe(ctx, h.channel)
	if _, err := sub.Receive(ctx); err != nil {
		_ = sub.Close()
		return fmt.Errorf("subscribing to %s: %w", h.channel, err)
	}

	messages := sub.Channel(redis.WithChannelSize(1024))
	go func() {
		defer func() { _ = sub.Close() }()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-messages:
				if !ok {
					return
				}
				h.dispatch([]byte(msg.Payload))
			}
		}
	}()
	return nil
}

// Publish sends a frame to every connection subscribed to topic, on every
// replica.
func (h *Hub) Publish(ctx context.Context, topic, eventType string, data any) error {
	return h.publish(ctx, []string{topic}, Frame{Type: eventType, Topic: topic, Data: data})
}

// PublishTo sends one frame to the union of several topics' subscribers. A
// connection subscribed to more than one of them receives it once. The frame
// carries no topic, since it was not addressed to a single one.
//
// It exists for events about a person rather than a place - their presence,
// a notification for them - which would otherwise cost one publish per topic
// and arrive as many copies.
func (h *Hub) PublishTo(ctx context.Context, topics []string, eventType string, data any) error {
	if len(topics) == 0 {
		return nil
	}
	return h.publish(ctx, topics, Frame{Type: eventType, Data: data})
}

func (h *Hub) publish(ctx context.Context, topics []string, f Frame) error {
	frame, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("encoding %s: %w", f.Type, err)
	}
	payload, err := json.Marshal(envelope{Topics: topics, Frame: frame})
	if err != nil {
		return fmt.Errorf("encoding envelope: %w", err)
	}
	return h.rdb.Publish(ctx, h.channel, payload).Err()
}

// Emit is Publish for callers that have already committed the change the
// event describes: a failure is logged rather than returned, because the
// write succeeded and losing the push must not turn it into an error.
func (h *Hub) Emit(ctx context.Context, topic, eventType string, data any) {
	if err := h.Publish(ctx, topic, eventType, data); err != nil {
		log.Printf("realtime: publishing %s to %s: %v", eventType, topic, err)
	}
}

func (h *Hub) dispatch(payload []byte) {
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		log.Printf("realtime: dropping malformed envelope: %v", err)
		return
	}

	if h.Tap != nil {
		for _, topic := range env.Topics {
			h.Tap(topic, env.Frame)
		}
	}

	// Snapshot under the lock, send outside it: Send never blocks, but a
	// subscriber list held across the loop would still serialise every
	// delivery behind every subscribe. A set, so a connection on several of
	// the topics is sent the frame once.
	h.mu.RLock()
	conns := make(map[*Conn]struct{})
	for _, topic := range env.Topics {
		for c := range h.topics[topic] {
			conns[c] = struct{}{}
		}
	}
	h.mu.RUnlock()

	for c := range conns {
		c.Send(env.Frame)
	}
}

// Subscribe adds the connection to a topic.
func (h *Hub) Subscribe(c *Conn, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.topics[topic] == nil {
		h.topics[topic] = make(map[*Conn]struct{})
	}
	h.topics[topic][c] = struct{}{}
	c.topics[topic] = struct{}{}
}

// Unsubscribe removes the connection from a topic.
func (h *Hub) Unsubscribe(c *Conn, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unsubscribeLocked(c, topic)
}

func (h *Hub) unsubscribeLocked(c *Conn, topic string) {
	delete(c.topics, topic)
	if subs := h.topics[topic]; subs != nil {
		delete(subs, c)
		if len(subs) == 0 {
			delete(h.topics, topic)
		}
	}
}

// track records a newly authenticated connection under its actor, and counts
// it as open. Called once, before the connection is served; Remove undoes it.
func (h *Hub) track(c *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()

	id := c.Identity.ID
	if h.actors[id] == nil {
		h.actors[id] = make(map[*Conn]struct{})
	}
	if _, ok := h.actors[id][c]; !ok {
		h.actors[id][c] = struct{}{}
		metrics.WebSocketConnections.Inc()
	}
}

// Remove drops the connection from every topic and from its actor's
// connections. Called once, when it closes.
func (h *Hub) Remove(c *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for topic := range c.topics {
		h.unsubscribeLocked(c, topic)
	}

	// Counted as closed only if track counted it as open, so the gauge
	// cannot drift whatever order the two are called in.
	id := c.Identity.ID
	if conns := h.actors[id]; conns != nil {
		if _, ok := conns[c]; ok {
			delete(conns, c)
			metrics.WebSocketConnections.Dec()
		}
		if len(conns) == 0 {
			delete(h.actors, id)
		}
	}
}

// Disconnect closes every socket this replica holds for the actor, and
// reports how many that was. cause is the verify failure the token would now
// meet - authn.ErrTokenSuspended or authn.ErrInvalidToken - and picks the
// close code, so a socket dropped this way is indistinguishable from one
// dropped by its periodic re-verify.
//
// It acts on this replica only. Whoever calls it must be called on every
// replica, since any of them may hold the actor's sockets.
func (h *Hub) Disconnect(actorID uuid.UUID, cause error) int {
	code, reason := closeFor(cause)

	// Snapshot under the lock, close outside it, as dispatch does.
	h.mu.RLock()
	conns := make([]*Conn, 0, len(h.actors[actorID]))
	for c := range h.actors[actorID] {
		conns = append(conns, c)
	}
	h.mu.RUnlock()

	for _, c := range conns {
		c.Close(code, reason)
	}
	return len(conns)
}

// ReverifyAll asks every socket on this replica to check its token with auth
// again within the next few seconds (Server.CatchUpSpread), rather than at
// its next scheduled re-verify, and reports how many it asked. It does not
// wait for the checks.
//
// It is how a replica catches up after a spell of not hearing token events:
// whatever was suspended, revoked or deleted meanwhile is refused by auth
// now, and its sockets close exactly as a scheduled re-verify would close
// them. A token that is still good loses nothing, and an auth outage counts
// toward the same tolerance as on a scheduled check.
func (h *Hub) ReverifyAll() int {
	h.mu.RLock()
	conns := make([]*Conn, 0, len(h.actors))
	for _, actorConns := range h.actors {
		for c := range actorConns {
			conns = append(conns, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range conns {
		c.requestReverify()
	}
	return len(conns)
}

// IsSubscribed reports whether the connection is subscribed to topic.
func (h *Hub) IsSubscribed(c *Conn, topic string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := c.topics[topic]
	return ok
}

// Topics returns the topics the connection is subscribed to.
func (h *Hub) Topics(c *Conn) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	topics := make([]string, 0, len(c.topics))
	for topic := range c.topics {
		topics = append(topics, topic)
	}
	return topics
}

// TopicCount reports how many topics the connection is subscribed to.
func (h *Hub) TopicCount(c *Conn) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(c.topics)
}

// Conns returns the local connections subscribed to topic.
func (h *Hub) Conns(topic string) []*Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()

	conns := make([]*Conn, 0, len(h.topics[topic]))
	for c := range h.topics[topic] {
		conns = append(conns, c)
	}
	return conns
}
