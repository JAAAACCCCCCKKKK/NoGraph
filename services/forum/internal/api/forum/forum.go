// Package forum serves boards, threads, posts and profiles over REST, and
// their live updates over WebSocket.
//
// Reads are public: a forum that cannot be read without signing in is a
// forum nobody links to. Writes need a usable token. Every write publishes an
// event after it commits, which is what the sockets deliver.
package forum

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/outbox"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/realtime"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const (
	maxTitleRunes = 200
	maxBodyRunes  = 20000

	defaultPageSize = 30
	maxPageSize     = 100

	// peerTimeout bounds a call to another service that only decorates a
	// response or sends a notification. Short, because the request does not
	// depend on the answer and must not wait long for it.
	peerTimeout = 2 * time.Second
)

// Handler serves the forum routes.
type Handler struct {
	DB       *gorm.DB
	Redis    redis.Cmdable
	Hub      *realtime.Hub
	Verifier authn.Verifier

	// Chat is the chat service. Nil is valid: profiles then report no
	// presence, and without an Outbox replies notify nobody.
	Chat chatv1.ChatServiceClient

	// Outbox, when set, is how a reply's notification reaches chat: recorded
	// in the reply's own transaction and relayed through RabbitMQ, so it is
	// neither lost to chat being down nor to the forum stopping. Nil when
	// AMQP_URL is unset; the notification then goes to chat's Notify RPC
	// after the reply commits, as best effort.
	Outbox *outbox.Outbox

	// WS is the socket endpoint, built by New.
	WS *realtime.Server
}

// Options carries what New cannot derive from its other arguments.
type Options struct {
	// OriginPatterns are the hosts allowed to open a socket from a browser.
	OriginPatterns []string
	// ReverifyEvery is how often an open socket's token is checked again.
	ReverifyEvery time.Duration
	// Outbox relays notifications through RabbitMQ; nil without a broker.
	Outbox *outbox.Outbox
}

// New builds the handler and its socket endpoint.
func New(db *gorm.DB, rdb redis.Cmdable, hub *realtime.Hub, verifier authn.Verifier, chat chatv1.ChatServiceClient, opts Options) *Handler {
	h := &Handler{DB: db, Redis: rdb, Hub: hub, Verifier: verifier, Chat: chat, Outbox: opts.Outbox}
	h.WS = &realtime.Server{
		Hub:            hub,
		Verifier:       verifier,
		OriginPatterns: opts.OriginPatterns,
		ReverifyEvery:  opts.ReverifyEvery,
		OnFrame:        h.handleFrame,
	}
	return h
}

// Routes mounts the forum.
func (h *Handler) Routes(r chi.Router) {
	// Public reads.
	r.Get("/boards", h.listBoards)
	r.Get("/boards/{slug}", h.getBoard)
	r.Get("/boards/{slug}/threads", h.listThreads)
	r.Get("/threads/{threadID}", h.getThread)
	r.Get("/threads/{threadID}/posts", h.listPosts)
	r.Get("/profiles/{actorID}", h.getProfile)

	// The socket authenticates itself: a browser cannot send a header on the
	// upgrade, so the token may arrive in the first frame instead.
	r.Get("/ws", h.WS.ServeHTTP)

	// Everything that changes something, or is about the caller.
	r.Group(func(r chi.Router) {
		r.Use(authn.Require(h.Verifier))
		// A budget per actor, on top of the per-IP one in the router, so that
		// several people behind one NAT do not compete for one bucket. The
		// Scope is what keeps the two from being the same Redis key.
		r.Use(ratelimit.Limit(ratelimit.Config{
			Scope: "actor", RequestsPerSecond: 5, Burst: 20, Redis: h.Redis,
		}))

		r.Post("/boards", h.createBoard)
		r.Post("/boards/{slug}/threads", h.createThread)
		r.Patch("/threads/{threadID}", h.updateThread)
		r.Delete("/threads/{threadID}", h.deleteThread)
		r.Post("/threads/{threadID}/posts", h.createPost)
		r.Patch("/posts/{postID}", h.updatePost)
		r.Delete("/posts/{postID}", h.deletePost)

		r.Get("/profiles/me", h.getMyProfile)
		r.Put("/profiles/me", h.putMyProfile)
	})
}

// ---- wire shapes ----------------------------------------------------------

// authorDTO names an actor. DisplayName is null until they set a profile;
// auth holds no name to fall back on.
type authorDTO struct {
	ID          uuid.UUID `json:"id"`
	DisplayName *string   `json:"display_name"`
}

type boardDTO struct {
	ID          uuid.UUID `json:"id"`
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type threadDTO struct {
	ID         uuid.UUID `json:"id"`
	BoardSlug  string    `json:"board_slug"`
	Title      string    `json:"title"`
	Author     authorDTO `json:"author"`
	Pinned     bool      `json:"pinned"`
	Locked     bool      `json:"locked"`
	PostCount  int       `json:"post_count"`
	LastPostAt time.Time `json:"last_post_at"`
	CreatedAt  time.Time `json:"created_at"`
}

type postDTO struct {
	ID       int64     `json:"id"`
	ThreadID uuid.UUID `json:"thread_id"`
	Author   authorDTO `json:"author"`
	// Body is empty when Deleted is true: a removed post leaves a placeholder
	// so the replies around it still make sense, but not its text.
	Body      string     `json:"body"`
	Deleted   bool       `json:"deleted"`
	CreatedAt time.Time  `json:"created_at"`
	EditedAt  *time.Time `json:"edited_at"`
}

func toBoardDTO(b models.Board) boardDTO {
	return boardDTO{ID: b.ID, Slug: b.Slug, Name: b.Name, Description: b.Description, CreatedAt: b.CreatedAt}
}

// threadRow is a thread with the slug of its board, which every response and
// every event topic needs.
type threadRow struct {
	models.Thread
	BoardSlug string
}

func toThreadDTO(t threadRow, names map[uuid.UUID]string) threadDTO {
	return threadDTO{
		ID: t.ID, BoardSlug: t.BoardSlug, Title: t.Title, Author: author(t.AuthorID, names),
		Pinned: t.Pinned, Locked: t.Locked, PostCount: t.PostCount,
		LastPostAt: t.LastPostAt, CreatedAt: t.CreatedAt,
	}
}

func toPostDTO(p models.Post, names map[uuid.UUID]string) postDTO {
	dto := postDTO{
		ID: p.ID, ThreadID: p.ThreadID, Author: author(p.AuthorID, names),
		Body: p.Body, CreatedAt: p.CreatedAt, EditedAt: p.EditedAt,
	}
	if p.DeletedAt != nil {
		dto.Body, dto.Deleted = "", true
	}
	return dto
}

func author(id uuid.UUID, names map[uuid.UUID]string) authorDTO {
	dto := authorDTO{ID: id}
	if name, ok := names[id]; ok {
		dto.DisplayName = &name
	}
	return dto
}

// ---- shared helpers -------------------------------------------------------

// names looks up the display names of a set of actors in one query. Actors
// with no profile are absent from the result.
func (h *Handler) names(ctx context.Context, ids ...uuid.UUID) (map[uuid.UUID]string, error) {
	out := make(map[uuid.UUID]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	var profiles []models.Profile
	if err := h.DB.WithContext(ctx).
		Select("actor_id", "display_name").
		Where("actor_id IN ?", ids).
		Find(&profiles).Error; err != nil {
		return nil, err
	}
	for _, p := range profiles {
		out[p.ActorID] = p.DisplayName
	}
	return out, nil
}

// threads is the base query for live threads joined to their board.
func (h *Handler) threads(ctx context.Context) *gorm.DB {
	return h.DB.WithContext(ctx).
		Table("threads").
		Select("threads.*, boards.slug AS board_slug").
		Joins("JOIN boards ON boards.id = threads.board_id").
		Where("threads.deleted_at IS NULL")
}

// loadThread fetches one live thread, writing the 400 or 404 itself and
// reporting false when it has.
func (h *Handler) loadThread(w http.ResponseWriter, r *http.Request) (threadRow, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "threadID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid thread id")
		return threadRow{}, false
	}

	var thread threadRow
	err = h.threads(r.Context()).Where("threads.id = ?", id).Take(&thread).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "thread not found")
		return threadRow{}, false
	}
	if err != nil {
		httpx.ServerError(w, "loading thread", err)
		return threadRow{}, false
	}
	return thread, true
}

// actor returns the verified caller. Every route that calls it is mounted
// behind authn.Require, so the identity is always present.
func actor(r *http.Request) authn.Identity {
	identity, _ := authn.FromContext(r.Context())
	return identity
}

// pageSize reads ?limit=, clamped to the allowed range.
func pageSize(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return defaultPageSize
	}
	return min(n, maxPageSize)
}

// cleanText trims a field and checks its length in characters, not bytes, so
// the limit means the same thing in every script.
func cleanText(s string, maxRunes int) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > maxRunes {
		return "", false
	}
	return s, true
}

// isUniqueViolation reports whether err is Postgres refusing a duplicate key.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// forgottenActorCode is the SQLSTATE the database raises when a write names
// an actor the forum has forgotten; see migration 000002_forgotten_actors.
const forgottenActorCode = "NGFA1"

// forgottenActor reports whether err is the database refusing a write because
// it names a forgotten actor, and which actor that was.
func forgottenActor(err error) (uuid.UUID, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != forgottenActorCode {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(pgErr.Detail)
	return id, err == nil
}

// boardTopic and threadTopic name the two kinds of topic a socket can
// subscribe to.
func boardTopic(slug string) string   { return "board:" + slug }
func threadTopic(id uuid.UUID) string { return "thread:" + id.String() }
