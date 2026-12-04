package chat

import (
	"net/http"
	"strconv"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	"github.com/go-chi/chi/v5"
)

// listNotifications returns the caller's inbox, newest first. ?unread=1
// keeps only the unread entries; ?before= is the previous page's next_before.
//
// unread_count and version describe the whole inbox, not the page, and come
// from the same snapshot as the entries: a client that applies this and then
// every push above version is in step with every other client of the actor.
// One with no socket polls this and compares version.
func (h *Handler) listNotifications(w http.ResponseWriter, r *http.Request) {
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "before must be a notification id")
			return
		}
		before = n
	}
	unreadOnly := r.URL.Query().Get("unread") == "1"

	page, err := h.Inbox.List(r.Context(), actor(r).ID, unreadOnly, before, pageSize(r))
	if err != nil {
		httpx.ServerError(w, "listing notifications", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"notifications": page.Entries,
		"next_before":   page.NextBefore,
		"unread_count":  page.Unread,
		"version":       page.Version,
	})
}

// markNotificationRead marks one of the caller's notifications read and
// answers with the inbox's state afterwards. The caller's other clients are
// told over their sockets. Someone else's notification is a 404, the same as
// one that does not exist.
func (h *Handler) markNotificationRead(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "notificationID"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid notification id")
		return
	}
	state, found, err := h.Inbox.MarkRead(r.Context(), actor(r).ID, id)
	if err != nil {
		httpx.ServerError(w, "marking notification read", err)
		return
	}
	if !found {
		httpx.WriteError(w, http.StatusNotFound, "notification not found")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, state)
}

// markAllNotificationsRead marks every one of the caller's notifications read
// and answers with the inbox's state afterwards. The caller's other clients
// are told over their sockets.
func (h *Handler) markAllNotificationsRead(w http.ResponseWriter, r *http.Request) {
	state, err := h.Inbox.MarkAllRead(r.Context(), actor(r).ID)
	if err != nil {
		httpx.ServerError(w, "marking notifications read", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, state)
}
