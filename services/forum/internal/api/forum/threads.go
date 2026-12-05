package forum

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// threadCursor is the position of the last thread on a page. It carries all
// three sort keys because the listing is ordered by all three: resuming from
// an id alone would skip or repeat threads whenever one was bumped in between.
type threadCursor struct {
	Pinned     bool      `json:"p"`
	LastPostAt time.Time `json:"t"`
	ID         uuid.UUID `json:"i"`
}

func (c threadCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeThreadCursor(s string) (threadCursor, bool) {
	var c threadCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &c) != nil || c.ID == uuid.Nil {
		return c, false
	}
	return c, true
}

// listThreads pages through a board: pinned threads first, then the most
// recently active.
//
// Keyset rather than OFFSET: a busy board reorders itself constantly, and an
// offset into a moving list both repeats and skips. It also stays an index
// range scan however deep the page is.
func (h *Handler) listThreads(w http.ResponseWriter, r *http.Request) {
	board, ok := h.loadBoard(w, r)
	if !ok {
		return
	}
	limit := pageSize(r)

	q := h.threads(r.Context()).Where("threads.board_id = ?", board.ID)
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		cursor, ok := decodeThreadCursor(raw)
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		// A row comparison, so Postgres walks the listing index from exactly
		// this position.
		q = q.Where("(threads.pinned, threads.last_post_at, threads.id) < (?, ?, ?)",
			cursor.Pinned, cursor.LastPostAt, cursor.ID)
	}

	// One extra row tells us whether another page exists without a count.
	var rows []threadRow
	if err := q.Order("threads.pinned DESC, threads.last_post_at DESC, threads.id DESC").
		Limit(limit + 1).Find(&rows).Error; err != nil {
		httpx.ServerError(w, "listing threads", err)
		return
	}

	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		encoded := threadCursor{Pinned: last.Pinned, LastPostAt: last.LastPostAt, ID: last.ID}.encode()
		next = &encoded
	}

	ids := make([]uuid.UUID, 0, len(rows))
	for _, t := range rows {
		ids = append(ids, t.AuthorID)
	}
	names, err := h.names(r.Context(), ids...)
	if err != nil {
		httpx.ServerError(w, "loading thread authors", err)
		return
	}

	out := make([]threadDTO, 0, len(rows))
	for _, t := range rows {
		out = append(out, toThreadDTO(t, names))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"threads": out, "next_cursor": next})
}

type createThreadRequest struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// createThread opens a thread together with its first post. The two are one
// transaction: a thread with no post, or a post with no thread, is not a
// state a reader should ever be able to observe.
func (h *Handler) createThread(w http.ResponseWriter, r *http.Request) {
	board, ok := h.loadBoard(w, r)
	if !ok {
		return
	}

	var req createThreadRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	title, ok := cleanText(req.Title, maxTitleRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "title must be 1-200 characters")
		return
	}
	body, ok := cleanText(req.Body, maxBodyRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "body must be 1-20000 characters")
		return
	}

	caller := actor(r)
	thread := models.Thread{BoardID: board.ID, AuthorID: caller.ID, Title: title, PostCount: 1}
	post := models.Post{AuthorID: caller.ID, Body: body}

	err := h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&thread).Error; err != nil {
			return err
		}
		post.ThreadID = thread.ID
		return tx.Create(&post).Error
	})
	if err != nil {
		httpx.ServerError(w, "creating thread", err)
		return
	}

	names, err := h.names(r.Context(), caller.ID)
	if err != nil {
		httpx.ServerError(w, "loading thread author", err)
		return
	}
	threadOut := toThreadDTO(threadRow{Thread: thread, BoardSlug: board.Slug}, names)
	postOut := toPostDTO(post, names)

	h.Hub.Emit(r.Context(), boardTopic(board.Slug), "thread.created", threadOut)

	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"thread": threadOut, "post": postOut})
}

func (h *Handler) getThread(w http.ResponseWriter, r *http.Request) {
	thread, ok := h.loadThread(w, r)
	if !ok {
		return
	}
	names, err := h.names(r.Context(), thread.AuthorID)
	if err != nil {
		httpx.ServerError(w, "loading thread author", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toThreadDTO(thread, names))
}

// updateThreadRequest uses pointers so that an absent field is left alone and
// "pinned": false is distinguishable from not mentioning pinned at all.
type updateThreadRequest struct {
	Title  *string `json:"title"`
	Pinned *bool   `json:"pinned"`
	Locked *bool   `json:"locked"`
}

// updateThread lets the author retitle their thread, and a moderator do that
// and pin or lock it.
func (h *Handler) updateThread(w http.ResponseWriter, r *http.Request) {
	thread, ok := h.loadThread(w, r)
	if !ok {
		return
	}

	var req updateThreadRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}

	caller := actor(r)
	moderator := caller.Can(models.PermModerate)
	if !moderator && thread.AuthorID != caller.ID {
		httpx.WriteError(w, http.StatusForbidden, "only the author or a moderator may edit this thread")
		return
	}
	if (req.Pinned != nil || req.Locked != nil) && !moderator {
		httpx.WriteError(w, http.StatusForbidden, "pinning and locking need the forum.moderate permission")
		return
	}

	updates := map[string]any{}
	if req.Title != nil {
		title, ok := cleanText(*req.Title, maxTitleRunes)
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "title must be 1-200 characters")
			return
		}
		updates["title"], thread.Title = title, title
	}
	if req.Pinned != nil {
		updates["pinned"], thread.Pinned = *req.Pinned, *req.Pinned
	}
	if req.Locked != nil {
		updates["locked"], thread.Locked = *req.Locked, *req.Locked
	}
	if len(updates) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "nothing to update")
		return
	}
	updates["updated_at"] = time.Now()

	if err := h.DB.WithContext(r.Context()).Model(&models.Thread{}).
		Where("id = ? AND deleted_at IS NULL", thread.ID).
		Updates(updates).Error; err != nil {
		httpx.ServerError(w, "updating thread", err)
		return
	}

	names, err := h.names(r.Context(), thread.AuthorID)
	if err != nil {
		httpx.ServerError(w, "loading thread author", err)
		return
	}
	out := toThreadDTO(thread, names)

	// Both audiences care: the board listing shows title, pin and lock, and
	// people inside the thread need to know it was just locked.
	h.Hub.Emit(r.Context(), boardTopic(thread.BoardSlug), "thread.updated", out)
	h.Hub.Emit(r.Context(), threadTopic(thread.ID), "thread.updated", out)

	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteThread(w http.ResponseWriter, r *http.Request) {
	thread, ok := h.loadThread(w, r)
	if !ok {
		return
	}

	caller := actor(r)
	if thread.AuthorID != caller.ID && !caller.Can(models.PermModerate) {
		httpx.WriteError(w, http.StatusForbidden, "only the author or a moderator may delete this thread")
		return
	}

	// With a broker the deletion is announced to the rest of the platform -
	// chat detaches the thread's room - and the announcement is recorded
	// with the deletion, so it exists exactly when the deletion does. Only
	// the request that actually deleted the thread records it.
	var deleted bool
	if err := h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.Thread{}).
			Where("id = ? AND deleted_at IS NULL", thread.ID).
			Update("deleted_at", time.Now())
		if res.Error != nil {
			return res.Error
		}
		if deleted = res.RowsAffected == 1; !deleted {
			return nil
		}
		return h.Outbox.RecordThreadDeleted(tx, thread.ID, thread.Title, thread.BoardSlug)
	}); err != nil {
		httpx.ServerError(w, "deleting thread", err)
		return
	}
	if deleted {
		h.Outbox.Wake()
	}

	gone := map[string]any{"id": thread.ID, "board_slug": thread.BoardSlug}
	h.Hub.Emit(r.Context(), boardTopic(thread.BoardSlug), "thread.deleted", gone)
	h.Hub.Emit(r.Context(), threadTopic(thread.ID), "thread.deleted", gone)

	w.WriteHeader(http.StatusNoContent)
}
