package forum

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/realtime"
	"github.com/google/uuid"
)

// maxSubscriptions caps the topics one socket may follow. A client reads one
// board or one thread at a time; this is room for a few tabs' worth, and a
// bound on what one connection can make the hub track.
const maxSubscriptions = 50

// handleFrame serves the forum socket's client frames:
//
//	{"type":"subscribe",   "topic":"board:general"}
//	{"type":"unsubscribe", "topic":"thread:<uuid>"}
//
// The socket is read-only beyond that. Posting goes through REST, which is
// where validation, authorization and rate limiting already live.
func (h *Handler) handleFrame(_ context.Context, c *realtime.Conn, frameType, ref string, raw []byte) {
	switch frameType {
	case "subscribe", "unsubscribe":
	default:
		c.SendError(ref, "unknown_type", "unknown frame type")
		return
	}

	var frame struct {
		Topic string `json:"topic"`
	}
	if json.Unmarshal(raw, &frame) != nil || !validTopic(frame.Topic) {
		c.SendError(ref, "bad_topic", `topic must be "board:<slug>" or "thread:<id>"`)
		return
	}

	if frameType == "unsubscribe" {
		h.Hub.Unsubscribe(c, frame.Topic)
		c.SendFrame(realtime.Frame{Type: "unsubscribed", Ref: ref, Topic: frame.Topic})
		return
	}

	if h.Hub.TopicCount(c) >= maxSubscriptions {
		c.SendError(ref, "too_many_subscriptions", "unsubscribe from a topic before adding another")
		return
	}
	// Existence is deliberately not checked. Everything a topic carries is
	// already public over REST, and a subscription to a board that does not
	// exist simply never receives anything.
	h.Hub.Subscribe(c, frame.Topic)
	c.SendFrame(realtime.Frame{Type: "subscribed", Ref: ref, Topic: frame.Topic})
}

// validTopic reports whether s names a board or a thread. Checked so a client
// cannot make the hub key its map on arbitrary strings.
func validTopic(s string) bool {
	if slug, ok := strings.CutPrefix(s, "board:"); ok {
		return slugPattern.MatchString(slug)
	}
	if id, ok := strings.CutPrefix(s, "thread:"); ok {
		parsed, err := uuid.Parse(id)
		// Canonical form only, so one thread has exactly one topic name.
		return err == nil && parsed.String() == id
	}
	return false
}
