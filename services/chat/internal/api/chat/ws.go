package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/google/uuid"
)

// onOpen subscribes a new socket to everything addressed to its actor and to
// every room they belong to, and marks them online.
func (h *Handler) onOpen(ctx context.Context, c *realtime.Conn) error {
	var roomIDs []uuid.UUID
	if err := h.DB.WithContext(ctx).
		Table("room_members").
		Where("actor_id = ?", c.Identity.ID).
		Pluck("room_id", &roomIDs).Error; err != nil {
		return err
	}

	h.Hub.Subscribe(c, actorTopic(c.Identity.ID))
	topics := make([]string, 0, len(roomIDs))
	for _, id := range roomIDs {
		topics = append(topics, roomTopic(id))
		h.Hub.Subscribe(c, topics[len(topics)-1])
	}

	cameOnline, err := h.Presence.Touch(ctx, c.Identity.ID, c.ID)
	if err != nil {
		// Presence is a courtesy. A socket that works but shows as offline is
		// better than one refused because Redis hiccuped.
		log.Printf("chat: recording presence: %v", err)
		return nil
	}
	if cameOnline {
		h.announcePresence(ctx, topics, c.Identity.ID, true)
	}
	return nil
}

// onHeartbeat renews the socket's presence claim so it does not age out.
func (h *Handler) onHeartbeat(ctx context.Context, c *realtime.Conn) {
	if _, err := h.Presence.Touch(ctx, c.Identity.ID, c.ID); err != nil && ctx.Err() == nil {
		log.Printf("chat: renewing presence: %v", err)
	}
}

// onClose releases the socket's presence claim, and tells the actor's rooms
// if that was their last socket.
func (h *Handler) onClose(c *realtime.Conn) {
	// The request context is already cancelled by the time a socket closes.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	wentOffline, err := h.Presence.Remove(ctx, c.Identity.ID, c.ID)
	if err != nil {
		log.Printf("chat: clearing presence: %v", err)
		return
	}
	if !wentOffline {
		return
	}

	var rooms []string
	for _, topic := range h.Hub.Topics(c) {
		if strings.HasPrefix(topic, "room:") {
			rooms = append(rooms, topic)
		}
	}
	h.announcePresence(ctx, rooms, c.Identity.ID, false)
}

// announcePresence tells everyone who shares a room with an actor that they
// came online or went offline. One publish to the union of the rooms, so a
// person who shares five rooms with them is told once.
func (h *Handler) announcePresence(ctx context.Context, rooms []string, actorID uuid.UUID, online bool) {
	err := h.Hub.PublishTo(ctx, rooms, "presence", map[string]any{"actor_id": actorID, "online": online})
	if err != nil {
		log.Printf("chat: announcing presence: %v", err)
	}
}

// onFrame serves the chat socket's client frames:
//
//	{"type":"message.send", "room_id":"<uuid>", "body":"...", "ref":"..."}
//	{"type":"typing",       "room_id":"<uuid>"}
func (h *Handler) onFrame(ctx context.Context, c *realtime.Conn, frameType, ref string, raw []byte) {
	var frame struct {
		RoomID string `json:"room_id"`
		Body   string `json:"body"`
	}
	_ = json.Unmarshal(raw, &frame)

	switch frameType {
	case "message.send", "typing":
	default:
		c.SendError(ref, "unknown_type", "unknown frame type")
		return
	}

	roomID, err := uuid.Parse(frame.RoomID)
	if err != nil {
		c.SendError(ref, "bad_room", "room_id must be a UUID")
		return
	}

	if frameType == "typing" {
		// Subscription is membership: a socket is subscribed to exactly the
		// rooms its actor is in, kept current by tap. Checking it costs no
		// query, which matters for a frame sent on every keystroke burst.
		if !h.Hub.IsSubscribed(c, roomTopic(roomID)) {
			c.SendError(ref, "not_member", errNotMember.Error())
			return
		}
		h.Hub.Emit(ctx, roomTopic(roomID), "typing", map[string]any{"room_id": roomID, "actor_id": c.Identity.ID})
		return
	}

	// The same path REST takes, membership check against the database
	// included: a message is durable, so it is authorized by the source of
	// truth rather than by what this socket happens to be subscribed to.
	msg, err := h.store(ctx, c.Identity, roomID, frame.Body)
	switch {
	case errors.Is(err, errBadBody):
		c.SendError(ref, "bad_body", err.Error())
	case errors.Is(err, errNotMember):
		c.SendError(ref, "not_member", err.Error())
	case err != nil:
		log.Printf("chat: sending message over socket: %v", err)
		c.SendError(ref, "internal", "internal server error")
	default:
		// The ack is queued for the sender before the room is told, so on
		// the sender's own socket it always precedes the message.created
		// that the whole room, sender included, receives. A client can
		// therefore reconcile its optimistic copy on the ack and treat the
		// event that follows as already seen.
		c.SendFrame(realtime.Frame{Type: "ack", Ref: ref, Data: msg})
		h.announce(ctx, msg)
	}
}

// tap keeps socket subscriptions in step with membership, on every replica.
//
// A membership change is written by whichever replica handled the request,
// but the sockets it affects may be held by any of them. So the change is
// announced on the room's topic like any other event, and each replica's hub
// passes it here before delivering it: the replica holding the affected
// actor's sockets subscribes or unsubscribes them, and the rest find they
// have nothing to do.
func (h *Handler) tap(topic string, frame []byte) {
	// Nearly every frame is a message; do not decode those to find out.
	if !strings.HasPrefix(topic, "room:") || !bytes.Contains(frame, []byte(`"type":"member.`)) {
		return
	}

	var event struct {
		Type string      `json:"type"`
		Data memberEvent `json:"data"`
	}
	if json.Unmarshal(frame, &event) != nil {
		return
	}

	switch event.Type {
	case "member.joined":
		// Before delivery, so the newcomer's own sockets hear that they
		// joined - which is how an open client learns of a new room.
		for _, c := range h.Hub.Conns(actorTopic(event.Data.ActorID)) {
			h.Hub.Subscribe(c, topic)
		}
	case "member.left":
		// They are told directly and then unsubscribed, so they hear that
		// they left but nothing said in the room afterwards.
		for _, c := range h.Hub.Conns(actorTopic(event.Data.ActorID)) {
			c.Send(frame)
			h.Hub.Unsubscribe(c, topic)
		}
	}
}
