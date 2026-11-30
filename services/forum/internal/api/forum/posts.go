package forum

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/outbox"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// listPosts pages through a thread oldest first. ?after= is the id of the
// last post already seen; ids are a sequence, so that is a complete cursor.
func (h *Handler) listPosts(w http.ResponseWriter, r *http.Request) {
	thread, ok := h.loadThread(w, r)
	if !ok {
		return
	}
	limit := pageSize(r)

	q := h.DB.WithContext(r.Context()).Where("thread_id = ?", thread.ID)
	if raw := r.URL.Query().Get("after"); raw != "" {
		after, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			httpx.WriteError(w, http.StatusBadRequest, "after must be a post id")
			return
		}
		q = q.Where("id > ?", after)
	}

	var posts []models.Post
	if err := q.Order("id").Limit(limit + 1).Find(&posts).Error; err != nil {
		httpx.ServerError(w, "listing posts", err)
		return
	}

	var next *int64
	if len(posts) > limit {
		posts = posts[:limit]
		next = &posts[len(posts)-1].ID
	}

	ids := make([]uuid.UUID, 0, len(posts))
	for _, p := range posts {
		ids = append(ids, p.AuthorID)
	}
	names, err := h.names(r.Context(), ids...)
	if err != nil {
		httpx.ServerError(w, "loading post authors", err)
		return
	}

	out := make([]postDTO, 0, len(posts))
	for _, p := range posts {
		out = append(out, toPostDTO(p, names))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"posts": out, "next_after": next})
}

type postRequest struct {
	Body string `json:"body"`
}

var (
	errThreadGone   = errors.New("thread not found")
	errThreadLocked = errors.New("thread is locked")
)

// createPost adds a reply.
func (h *Handler) createPost(w http.ResponseWriter, r *http.Request) {
	thread, ok := h.loadThread(w, r)
	if !ok {
		return
	}

	var req postRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	body, ok := cleanText(req.Body, maxBodyRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "body must be 1-20000 characters")
		return
	}

	caller := actor(r)
	moderator := caller.Can(models.PermModerate)
	post := models.Post{ThreadID: thread.ID, AuthorID: caller.ID, Body: body}

	err := h.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		// Lock the thread row and re-read its state inside the transaction.
		// The check above ran on a snapshot: without this, a reply racing a
		// lock or a delete could land in a thread that had just been closed,
		// and two concurrent replies could both read the same post_count.
		var current models.Thread
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "locked", "deleted_at").
			Where("id = ?", thread.ID).Take(&current).Error; err != nil {
			return err
		}
		if current.DeletedAt != nil {
			return errThreadGone
		}
		if current.Locked && !moderator {
			return errThreadLocked
		}

		if err := tx.Create(&post).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Thread{}).Where("id = ?", thread.ID).Updates(map[string]any{
			"post_count":   gorm.Expr("post_count + 1"),
			"last_post_at": post.CreatedAt,
		}).Error; err != nil {
			return err
		}

		// The author hears of the reply through chat. With a broker the
		// notification is recorded here, with the reply: it exists exactly
		// when the reply does, and is relayed even if chat is down or this
		// process stops right after the commit.
		if h.Outbox == nil || thread.AuthorID == caller.ID {
			return nil
		}
		replier, err := displayName(tx, caller.ID)
		if err != nil {
			return err
		}
		return h.Outbox.RecordNotification(tx, []uuid.UUID{thread.AuthorID}, replyNotification(thread, post, replier))
	})
	switch {
	case errors.Is(err, errThreadGone), errors.Is(err, gorm.ErrRecordNotFound):
		httpx.WriteError(w, http.StatusNotFound, "thread not found")
		return
	case errors.Is(err, errThreadLocked):
		httpx.WriteError(w, http.StatusForbidden, "this thread is locked")
		return
	case err != nil:
		httpx.ServerError(w, "creating post", err)
		return
	}

	thread.PostCount++
	thread.LastPostAt = post.CreatedAt

	names, err := h.names(r.Context(), caller.ID, thread.AuthorID)
	if err != nil {
		httpx.ServerError(w, "loading post author", err)
		return
	}
	out := toPostDTO(post, names)

	h.Hub.Emit(r.Context(), threadTopic(thread.ID), "post.created", out)
	// The board listing reorders on activity, so the board hears about it too.
	h.Hub.Emit(r.Context(), boardTopic(thread.BoardSlug), "thread.updated", toThreadDTO(thread, names))

	switch {
	case thread.AuthorID == caller.ID:
		// Replying to your own thread notifies nobody.
	case h.Outbox != nil:
		// Recorded with the reply; send it now rather than on the next poll.
		h.Outbox.Wake()
	default:
		h.notifyReply(thread, post, names[caller.ID])
	}

	httpx.WriteJSON(w, http.StatusCreated, out)
}

// Limits chat puts on a notification, in characters; see Notification in
// proto/nograph/events/v1/notification.proto. Text is cut to fit rather than
// sent and refused.
const (
	maxNotificationTitle = 200
	replyExcerpt         = 140
)

// replyNotification is what a thread's author is told when replier - a
// display name, or "" for someone with none - replies to it.
func replyNotification(thread threadRow, post models.Post, replier string) outbox.Notification {
	if replier == "" {
		replier = "Someone"
	}
	return outbox.Notification{
		Kind:  "forum.reply",
		Title: excerpt(replier+" replied to "+thread.Title, maxNotificationTitle),
		Body:  excerpt(post.Body, replyExcerpt),
		Link:  "/threads/" + thread.ID.String(),
	}
}

// displayName reads an actor's display name, or "" if they have set none.
func displayName(db *gorm.DB, actorID uuid.UUID) (string, error) {
	var names []string
	if err := db.Model(&models.Profile{}).Where("actor_id = ?", actorID).
		Limit(1).Pluck("display_name", &names).Error; err != nil {
		return "", fmt.Errorf("loading the replier's name: %w", err)
	}
	if len(names) == 0 {
		return "", nil
	}
	return names[0], nil
}

// notifyReply tells the thread's author, through the chat service's Notify
// RPC, that someone replied. It is the path for a forum with no broker; with
// one, the notification travels through the outbox instead.
//
// It runs detached from the request: the reply is already committed, the
// caller is owed their 201 now, and a slow or absent chat service must cost
// them nothing. Failure is logged and otherwise ignored, which is the
// difference the broker makes: here a notification is lost if chat is down,
// or if this process stops before the call is made.
func (h *Handler) notifyReply(thread threadRow, post models.Post, replier string) {
	if h.Chat == nil {
		return
	}
	n := replyNotification(thread, post, replier)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), peerTimeout)
		defer cancel()

		_, err := h.Chat.Notify(ctx, &chatv1.NotifyRequest{
			ActorIds:     []string{thread.AuthorID.String()},
			Notification: &chatv1.Notification{Kind: n.Kind, Title: n.Title, Body: n.Body, Link: n.Link},
		})
		if err != nil {
			log.Printf("forum: notifying %s of a reply: %v", thread.AuthorID, err)
		}
	}()
}

// excerpt shortens s to at most n characters, on a character boundary.
func excerpt(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n-1]) + "…"
}

// postRow is a post with the state of its thread, which decides who may
// change it.
type postRow struct {
	models.Post
	BoardSlug     string
	ThreadLocked  bool
	ThreadDeleted *time.Time
}

// loadPost fetches the post named in the URL along with its thread, writing
// the 400 or 404 itself and reporting false when it has. A post in a deleted
// thread is not found, and neither is one already deleted.
func (h *Handler) loadPost(w http.ResponseWriter, r *http.Request) (postRow, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "postID"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid post id")
		return postRow{}, false
	}

	var post postRow
	err = h.DB.WithContext(r.Context()).
		Table("posts").
		Select("posts.*, boards.slug AS board_slug, threads.locked AS thread_locked, threads.deleted_at AS thread_deleted").
		Joins("JOIN threads ON threads.id = posts.thread_id").
		Joins("JOIN boards ON boards.id = threads.board_id").
		Where("posts.id = ?", id).
		Take(&post).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && (post.DeletedAt != nil || post.ThreadDeleted != nil)) {
		httpx.WriteError(w, http.StatusNotFound, "post not found")
		return postRow{}, false
	}
	if err != nil {
		httpx.ServerError(w, "loading post", err)
		return postRow{}, false
	}
	return post, true
}

// updatePost edits a post's text. Only its author may: a moderator who
// rewrote someone's words would be putting words in their mouth, so
// moderation removes a post rather than editing it.
func (h *Handler) updatePost(w http.ResponseWriter, r *http.Request) {
	post, ok := h.loadPost(w, r)
	if !ok {
		return
	}

	caller := actor(r)
	if post.AuthorID != caller.ID {
		httpx.WriteError(w, http.StatusForbidden, "only the author may edit this post")
		return
	}
	if post.ThreadLocked && !caller.Can(models.PermModerate) {
		httpx.WriteError(w, http.StatusForbidden, "this thread is locked")
		return
	}

	var req postRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	body, ok := cleanText(req.Body, maxBodyRunes)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "body must be 1-20000 characters")
		return
	}

	now := time.Now()
	if err := h.DB.WithContext(r.Context()).Model(&models.Post{}).
		Where("id = ? AND deleted_at IS NULL", post.ID).
		Updates(map[string]any{"body": body, "edited_at": now}).Error; err != nil {
		httpx.ServerError(w, "updating post", err)
		return
	}
	post.Body, post.EditedAt = body, &now

	names, err := h.names(r.Context(), post.AuthorID)
	if err != nil {
		httpx.ServerError(w, "loading post author", err)
		return
	}
	out := toPostDTO(post.Post, names)

	h.Hub.Emit(r.Context(), threadTopic(post.ThreadID), "post.updated", out)
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) deletePost(w http.ResponseWriter, r *http.Request) {
	post, ok := h.loadPost(w, r)
	if !ok {
		return
	}

	caller := actor(r)
	if post.AuthorID != caller.ID && !caller.Can(models.PermModerate) {
		httpx.WriteError(w, http.StatusForbidden, "only the author or a moderator may delete this post")
		return
	}

	if err := h.DB.WithContext(r.Context()).Model(&models.Post{}).
		Where("id = ? AND deleted_at IS NULL", post.ID).
		Update("deleted_at", time.Now()).Error; err != nil {
		httpx.ServerError(w, "deleting post", err)
		return
	}

	h.Hub.Emit(r.Context(), threadTopic(post.ThreadID), "post.deleted",
		map[string]any{"id": post.ID, "thread_id": post.ThreadID})
	w.WriteHeader(http.StatusNoContent)
}
