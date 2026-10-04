package chat

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	errNotMember = errors.New("not a member of this room")
	errBadBody   = errors.New("body must be 1-4000 characters")
)

// store validates and writes a message. Together with announce it is the
// single path a message takes, whether it arrived over REST or over the
// socket, so the two cannot disagree about who may post, what a valid body
// is, or what the room is told.
//
// The two halves are separate so that a caller can answer the sender between
// them: the socket acknowledges a message before the room hears of it.
//
// A caller who is not in the room gets errNotMember whether or not the room
// exists, so sending cannot be used to probe for private rooms.
func (h *Handler) store(ctx context.Context, caller authn.Identity, roomID uuid.UUID, body string) (messageDTO, error) {
	body, ok := cleanText(body, maxBodyRunes)
	if !ok {
		return messageDTO{}, errBadBody
	}

	role, err := h.roleIn(ctx, roomID, caller.ID)
	if err != nil {
		return messageDTO{}, err
	}
	if role == "" {
		return messageDTO{}, errNotMember
	}

	msg := models.Message{RoomID: roomID, AuthorID: caller.ID, Body: body}
	if err := h.DB.WithContext(ctx).Create(&msg).Error; err != nil {
		return messageDTO{}, err
	}

	return toMessageDTO(msg), nil
}

// announce tells a room about a stored message.
func (h *Handler) announce(ctx context.Context, msg messageDTO) {
	h.Hub.Emit(ctx, roomTopic(msg.RoomID), "message.created", msg)
}

type messageRequest struct {
	Body string `json:"body"`
}

func (h *Handler) postMessage(w http.ResponseWriter, r *http.Request) {
	roomID, err := uuid.Parse(chi.URLParam(r, "roomID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid room id")
		return
	}
	var req messageRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}

	out, err := h.store(r.Context(), actor(r), roomID, req.Body)
	switch {
	case errors.Is(err, errBadBody):
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errNotMember):
		httpx.WriteError(w, http.StatusForbidden, err.Error())
	case err != nil:
		httpx.ServerError(w, "sending message", err)
	default:
		h.announce(r.Context(), out)
		httpx.WriteJSON(w, http.StatusCreated, out)
	}
}

// listMessages pages back through a room's history, newest first. ?before=
// is the id of the oldest message already seen; ids are a sequence, so that
// is a complete cursor, and a message arriving mid-scroll cannot shift the
// page the way an offset would.
func (h *Handler) listMessages(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	limit := pageSize(r)

	q := h.DB.WithContext(r.Context()).Where("room_id = ?", a.room.ID)
	if raw := r.URL.Query().Get("before"); raw != "" {
		before, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || before <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "before must be a message id")
			return
		}
		q = q.Where("id < ?", before)
	}

	var messages []models.Message
	if err := q.Order("id DESC").Limit(limit + 1).Find(&messages).Error; err != nil {
		httpx.ServerError(w, "listing messages", err)
		return
	}

	var next *int64
	if len(messages) > limit {
		messages = messages[:limit]
		next = &messages[len(messages)-1].ID
	}

	out := make([]messageDTO, 0, len(messages))
	for _, m := range messages {
		out = append(out, toMessageDTO(m))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"messages": out, "next_before": next})
}

// loadMessage fetches the live message named in the URL, writing the 400 or
// 404 itself and reporting false when it has.
func (h *Handler) loadMessage(w http.ResponseWriter, r *http.Request) (models.Message, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "messageID"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid message id")
		return models.Message{}, false
	}

	var msg models.Message
	err = h.DB.WithContext(r.Context()).Where("id = ? AND deleted_at IS NULL", id).Take(&msg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "message not found")
		return msg, false
	}
	if err != nil {
		httpx.ServerError(w, "loading message", err)
		return msg, false
	}
	return msg, true
}

// updateMessage edits a message's text. Only its author may: a moderator who
// rewrote someone's words would be putting words in their mouth, so
// moderation removes a message rather than editing it.
func (h *Handler) updateMessage(w http.ResponseWriter, r *http.Request) {
	msg, ok := h.loadMessage(w, r)
	if !ok {
		return
	}
	// Not the author's and not found are the same answer, so a message id
	// cannot be used to learn that a room the caller is not in is active.
	if msg.AuthorID != actor(r).ID {
		httpx.WriteError(w, http.StatusNotFound, "message not found")
		return
	}

	var req messageRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	body, ok := cleanText(req.Body, maxBodyRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errBadBody.Error())
		return
	}

	now := time.Now()
	if err := h.DB.WithContext(r.Context()).Model(&models.Message{}).
		Where("id = ? AND deleted_at IS NULL", msg.ID).
		Updates(map[string]any{"body": body, "edited_at": now}).Error; err != nil {
		httpx.ServerError(w, "updating message", err)
		return
	}
	msg.Body, msg.EditedAt = body, &now

	out := toMessageDTO(msg)
	h.Hub.Emit(r.Context(), roomTopic(msg.RoomID), "message.updated", out)
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteMessage(w http.ResponseWriter, r *http.Request) {
	msg, ok := h.loadMessage(w, r)
	if !ok {
		return
	}
	caller := actor(r)
	if msg.AuthorID != caller.ID && !caller.Can(models.PermModerate) {
		httpx.WriteError(w, http.StatusNotFound, "message not found")
		return
	}

	if err := h.DB.WithContext(r.Context()).Model(&models.Message{}).
		Where("id = ? AND deleted_at IS NULL", msg.ID).
		Update("deleted_at", time.Now()).Error; err != nil {
		httpx.ServerError(w, "deleting message", err)
		return
	}

	h.Hub.Emit(r.Context(), roomTopic(msg.RoomID), "message.deleted",
		map[string]any{"id": msg.ID, "room_id": msg.RoomID})
	w.WriteHeader(http.StatusNoContent)
}
