package chat

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maxRoomsListed caps a room listing. An actor in more rooms than this is
// well past what a client can show at once.
const maxRoomsListed = 500

// listMyRooms returns the rooms the caller belongs to, newest first.
func (h *Handler) listMyRooms(w http.ResponseWriter, r *http.Request) {
	caller := actor(r)

	var rows []struct {
		models.Room
		Role string
	}
	if err := h.DB.WithContext(r.Context()).
		Table("rooms").
		Select("rooms.*, room_members.role AS role").
		Joins("JOIN room_members ON room_members.room_id = rooms.id").
		Where("room_members.actor_id = ?", caller.ID).
		Order("rooms.created_at DESC, rooms.id DESC").
		Limit(maxRoomsListed).
		Find(&rows).Error; err != nil {
		httpx.ServerError(w, "listing rooms", err)
		return
	}

	out := make([]roomDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, toRoomDTO(row.Room, caller.ID, row.Role))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"rooms": out})
}

// listPublicRooms returns rooms anyone may join, newest first. ?thread_id=
// narrows it to the room discussing one forum thread, which is how a client
// finds "the chat for this thread".
func (h *Handler) listPublicRooms(w http.ResponseWriter, r *http.Request) {
	caller := actor(r)

	q := h.DB.WithContext(r.Context()).Where("kind = ?", models.KindPublic)
	if raw := r.URL.Query().Get("thread_id"); raw != "" {
		threadID, err := uuid.Parse(raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid thread_id")
			return
		}
		q = q.Where("thread_id = ?", threadID)
	}

	var rooms []models.Room
	if err := q.Order("created_at DESC, id DESC").Limit(pageSize(r)).Find(&rooms).Error; err != nil {
		httpx.ServerError(w, "listing public rooms", err)
		return
	}

	out := make([]roomDTO, 0, len(rooms))
	for _, room := range rooms {
		out = append(out, toRoomDTO(room, caller.ID, ""))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"rooms": out})
}

type createRoomRequest struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	ThreadID *string `json:"thread_id"`
}

// createRoom opens a public or private room with the caller as its owner.
func (h *Handler) createRoom(w http.ResponseWriter, r *http.Request) {
	var req createRoomRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}

	name, ok := cleanText(req.Name, maxNameRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "name must be 1-80 characters")
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = models.KindPublic
	}
	// Direct rooms are opened with POST /dms, which finds an existing one
	// rather than creating a second.
	if kind != models.KindPublic && kind != models.KindPrivate {
		httpx.WriteError(w, http.StatusBadRequest, `kind must be "public" or "private"`)
		return
	}

	caller := actor(r)
	room := models.Room{Kind: kind, Name: name, CreatedBy: caller.ID}

	if req.ThreadID != nil {
		threadID, err := uuid.Parse(*req.ThreadID)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid thread_id")
			return
		}
		if status, msg := h.checkThread(r.Context(), threadID); status != 0 {
			httpx.WriteError(w, status, msg)
			return
		}
		room.ThreadID = &threadID
	}

	err := h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&room).Error; err != nil {
			return err
		}
		return tx.Create(&models.RoomMember{RoomID: room.ID, ActorID: caller.ID, Role: models.RoleOwner}).Error
	})
	if err != nil {
		if isUniqueViolation(err) {
			httpx.WriteError(w, http.StatusConflict, "this thread already has a room")
			return
		}
		if refuseForgotten(w, r, err) {
			return
		}
		httpx.ServerError(w, "creating room", err)
		return
	}

	// The creator's open sockets learn of the room, and start following it,
	// from this event; see tap.
	h.Hub.Emit(r.Context(), roomTopic(room.ID), "member.joined",
		memberEvent{RoomID: room.ID, ActorID: caller.ID, Role: models.RoleOwner})

	httpx.WriteJSON(w, http.StatusCreated, toRoomDTO(room, caller.ID, models.RoleOwner))
}

// checkThread asks the forum whether a thread exists. It returns a zero
// status when it does, and otherwise the response to give.
//
// This fails closed. A room attached to a thread that does not exist is a
// dangling reference nothing would ever clean up, so when the forum cannot be
// asked the answer is "not now", not "go ahead".
func (h *Handler) checkThread(ctx context.Context, threadID uuid.UUID) (int, string) {
	if h.Forum == nil {
		return http.StatusServiceUnavailable, "rooms cannot be attached to a thread: the forum service is not configured"
	}

	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()

	_, err := h.Forum.GetThread(ctx, &forumv1.GetThreadRequest{Id: threadID.String()})
	switch status.Code(err) {
	case codes.OK:
		return 0, ""
	case codes.NotFound:
		return http.StatusNotFound, "thread not found"
	default:
		log.Printf("chat: asking forum about thread %s: %v", threadID, err)
		return http.StatusServiceUnavailable, "forum service unavailable"
	}
}

type openDirectRequest struct {
	ActorID string `json:"actor_id"`
}

// openDirect returns the direct room between the caller and another actor,
// creating it if this is the first time either has asked.
func (h *Handler) openDirect(w http.ResponseWriter, r *http.Request) {
	var req openDirectRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	peer, err := uuid.Parse(req.ActorID)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid actor_id")
		return
	}
	caller := actor(r)
	if peer == caller.ID {
		httpx.WriteError(w, http.StatusBadRequest, "a direct room needs two different actors")
		return
	}

	key := dmKey(caller.ID, peer)

	room, found, err := h.findDirect(r.Context(), key)
	if err != nil {
		httpx.ServerError(w, "finding direct room", err)
		return
	}
	if found {
		httpx.WriteJSON(w, http.StatusOK, toRoomDTO(room, caller.ID, models.RoleMember))
		return
	}
	// Only for a new room: an existing one was checked when it was made.
	if !h.actorExists(w, r, peer) {
		return
	}

	room = models.Room{Kind: models.KindDirect, DMKey: &key, CreatedBy: caller.ID}
	err = h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&room).Error; err != nil {
			return err
		}
		// Neither is the owner: a direct room belongs to both, and neither
		// can remove the other from it. Written in a fixed order - the
		// dm_key's - because each row takes its actor's lock (migration
		// 000002_forgotten_actors), and two transactions that each take two
		// locks must take them in the same order.
		first, second := caller.ID, peer
		if first.String() > second.String() {
			first, second = second, first
		}
		return tx.Create(&[]models.RoomMember{
			{RoomID: room.ID, ActorID: first, Role: models.RoleMember},
			{RoomID: room.ID, ActorID: second, Role: models.RoleMember},
		}).Error
	})
	if isUniqueViolation(err) {
		// Both of them asked at once and the other request won. The unique
		// index on dm_key is what turned that race into this branch instead
		// of into two rooms.
		room, found, err = h.findDirect(r.Context(), key)
		if err == nil && !found {
			err = errors.New("direct room vanished after a unique violation")
		}
		if err != nil {
			httpx.ServerError(w, "finding direct room", err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, toRoomDTO(room, caller.ID, models.RoleMember))
		return
	}
	if err != nil {
		if refuseForgotten(w, r, err) {
			return
		}
		httpx.ServerError(w, "creating direct room", err)
		return
	}

	for _, id := range []uuid.UUID{caller.ID, peer} {
		h.Hub.Emit(r.Context(), roomTopic(room.ID), "member.joined",
			memberEvent{RoomID: room.ID, ActorID: id, Role: models.RoleMember})
	}
	httpx.WriteJSON(w, http.StatusCreated, toRoomDTO(room, caller.ID, models.RoleMember))
}

func (h *Handler) findDirect(ctx context.Context, key string) (models.Room, bool, error) {
	var room models.Room
	err := h.DB.WithContext(ctx).Where("dm_key = ?", key).Take(&room).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return room, false, nil
	}
	return room, err == nil, err
}

func (h *Handler) getRoom(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toRoomDTO(a.room, actor(r).ID, a.role))
}

// joinRoom adds the caller to a public room. Joining a room you are already
// in is not an error.
func (h *Handler) joinRoom(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	caller := actor(r)

	if a.member() {
		httpx.WriteJSON(w, http.StatusOK, toRoomDTO(a.room, caller.ID, a.role))
		return
	}
	if a.room.Kind != models.KindPublic {
		httpx.WriteError(w, http.StatusForbidden, "only public rooms can be joined; ask the owner to add you")
		return
	}

	added, err := h.insertMember(r.Context(), a.room.ID, caller.ID)
	if err != nil {
		if refuseForgotten(w, r, err) {
			return
		}
		httpx.ServerError(w, "joining room", err)
		return
	}
	if added {
		h.Hub.Emit(r.Context(), roomTopic(a.room.ID), "member.joined",
			memberEvent{RoomID: a.room.ID, ActorID: caller.ID, Role: models.RoleMember})
	}
	httpx.WriteJSON(w, http.StatusOK, toRoomDTO(a.room, caller.ID, models.RoleMember))
}

// insertMember adds an actor to a room as an ordinary member, reporting
// whether a row was actually written. ON CONFLICT DO NOTHING makes two
// concurrent joins one membership and one event rather than an error.
func (h *Handler) insertMember(ctx context.Context, roomID, actorID uuid.UUID) (bool, error) {
	res := h.DB.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&models.RoomMember{RoomID: roomID, ActorID: actorID, Role: models.RoleMember})
	return res.RowsAffected == 1, res.Error
}

func (h *Handler) leaveRoom(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	h.removeFromRoom(w, r, a, actor(r).ID)
}

// removeFromRoom deletes one membership and announces it. Shared by leaving
// and by being removed, which differ only in who is asking.
func (h *Handler) removeFromRoom(w http.ResponseWriter, r *http.Request, a access, target uuid.UUID) {
	if a.room.Kind == models.KindDirect {
		// A direct room is defined by its two members. With one gone it would
		// be a room nobody could be added to and the other could not escape.
		httpx.WriteError(w, http.StatusBadRequest, "direct rooms have a fixed membership")
		return
	}

	res := h.DB.WithContext(r.Context()).
		Where("room_id = ? AND actor_id = ?", a.room.ID, target).
		Delete(&models.RoomMember{})
	if res.Error != nil {
		httpx.ServerError(w, "removing member", res.Error)
		return
	}
	if res.RowsAffected == 0 {
		httpx.WriteError(w, http.StatusNotFound, "not a member of this room")
		return
	}

	h.Hub.Emit(r.Context(), roomTopic(a.room.ID), "member.left",
		memberEvent{RoomID: a.room.ID, ActorID: target})
	w.WriteHeader(http.StatusNoContent)
}

// ForgetActor takes an actor whose token has been deleted out of every room
// it belonged to, exactly as if it had left each one: the rooms' other
// members are sent member.left. A private room it owned is left without an
// owner, as it would be had the owner walked out. Its notification inbox is
// deleted.
//
// Direct rooms are the exception, as they are for leaving: one is defined by
// its two members, and the person on the other side keeps the conversation
// whole. Messages stay everywhere, since they are part of other people's
// conversations.
//
// The actor is also recorded as forgotten, and from then on the database
// refuses any new membership for it, in any room and whoever asks. That
// covers a request the token made just before it was deleted that reaches the
// database only now, and anyone naming the actor later. The actor's lock,
// taken first and held to the commit, makes sure a write in flight either
// finishes before this removal or sees the record (migration
// 000002_forgotten_actors).
//
// It runs once for each token.deleted event, at least once, so it is safe to
// repeat: memberships that are already gone are nothing to do, and announce
// nothing. The announcement follows the commit, so a crash between the two
// loses the push, not the removal - clients re-read membership over REST
// after a reconnect, as they do for any missed push.
func (h *Handler) ForgetActor(ctx context.Context, actor uuid.UUID) error {
	var left []struct{ RoomID uuid.UUID }
	err := h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT lock_actor(?)", actor).Error; err != nil {
			return err
		}
		if err := tx.Exec(
			"INSERT INTO forgotten_actors (actor_id) VALUES (?) ON CONFLICT DO NOTHING", actor,
		).Error; err != nil {
			return err
		}
		// The inbox goes too: it is addressed to an actor that no longer
		// exists, and the trigger on notifications keeps it from refilling.
		if err := tx.Where("actor_id = ?", actor).Delete(&models.Notification{}).Error; err != nil {
			return err
		}
		if err := tx.Exec("DELETE FROM inbox_versions WHERE actor_id = ?", actor).Error; err != nil {
			return err
		}
		return tx.Raw(`
			DELETE FROM room_members AS m
			USING rooms AS r
			WHERE m.room_id = r.id AND m.actor_id = ? AND r.kind <> ?
			RETURNING m.room_id`, actor, models.KindDirect).
			Scan(&left).Error
	})
	if err != nil {
		return fmt.Errorf("forgetting %s: %w", actor, err)
	}

	for _, room := range left {
		h.Hub.Emit(ctx, roomTopic(room.RoomID), "member.left", memberEvent{RoomID: room.RoomID, ActorID: actor})
	}
	if len(left) > 0 {
		log.Printf("chat: removed deleted token %s from %d room(s)", actor, len(left))
	}
	return nil
}
