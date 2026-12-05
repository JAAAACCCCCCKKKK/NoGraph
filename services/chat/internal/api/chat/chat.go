// Package chat serves rooms, memberships and messages over REST, and the
// live conversation over WebSocket.
//
// Unlike the forum, nothing here is public: every route needs a usable token,
// and what a caller may see is decided by which rooms they belong to.
package chat

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/presence"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const (
	maxNameRunes = 80
	maxBodyRunes = 4000

	defaultPageSize = 50
	maxPageSize     = 100

	// peerTimeout bounds a call to another service made on behalf of a
	// request.
	peerTimeout = 2 * time.Second
)

// Handler serves the chat routes.
type Handler struct {
	DB       *gorm.DB
	Redis    redis.Cmdable
	Hub      *realtime.Hub
	Verifier authn.Verifier
	Presence *presence.Tracker
	// Inbox stores each actor's notifications and pushes new ones to their
	// sockets.
	Inbox *inbox.Store

	// Forum is the forum service. Nil is valid: rooms then cannot be attached
	// to a thread and member lists carry no display names.
	Forum forumv1.ForumServiceClient

	// WS is the socket endpoint, built by New.
	WS *realtime.Server
}

// Options carries what New cannot derive from its other arguments.
type Options struct {
	// OriginPatterns are the hosts allowed to open a socket from a browser.
	OriginPatterns []string
	// ReverifyEvery is how often an open socket's token is checked again.
	ReverifyEvery time.Duration
}

// New builds the handler and its socket endpoint, and installs the handler's
// tap on the hub. The hub must not have been started yet: the tap is read by
// the hub's delivery loop from the moment it starts.
func New(db *gorm.DB, rdb redis.Cmdable, hub *realtime.Hub, verifier authn.Verifier, forum forumv1.ForumServiceClient, opts Options) *Handler {
	h := &Handler{
		DB: db, Redis: rdb, Hub: hub, Verifier: verifier, Forum: forum,
		Presence: presence.New(rdb),
		Inbox:    inbox.New(db, hub),
	}
	hub.Tap = h.tap
	h.WS = &realtime.Server{
		Hub:            hub,
		Verifier:       verifier,
		OriginPatterns: opts.OriginPatterns,
		ReverifyEvery:  opts.ReverifyEvery,
		OnOpen:         h.onOpen,
		OnFrame:        h.onFrame,
		OnHeartbeat:    h.onHeartbeat,
		OnClose:        h.onClose,
	}
	return h
}

// Routes mounts the chat service.
func (h *Handler) Routes(r chi.Router) {
	// The socket authenticates itself: a browser cannot send a header on the
	// upgrade, so the token may arrive in the first frame instead.
	r.Get("/ws", h.WS.ServeHTTP)

	r.Group(func(r chi.Router) {
		r.Use(authn.Require(h.Verifier))
		// A budget per actor, on top of the per-IP one in the router. The
		// Scope is what keeps the two from being the same Redis key.
		r.Use(ratelimit.Limit(ratelimit.Config{
			Scope: "actor", RequestsPerSecond: 10, Burst: 40, Redis: h.Redis,
		}))

		r.Get("/rooms", h.listMyRooms)
		r.Post("/rooms", h.createRoom)
		r.Get("/rooms/public", h.listPublicRooms)
		r.Post("/dms", h.openDirect)

		r.Get("/rooms/{roomID}", h.getRoom)
		r.Post("/rooms/{roomID}/join", h.joinRoom)
		r.Post("/rooms/{roomID}/leave", h.leaveRoom)

		r.Get("/rooms/{roomID}/members", h.listMembers)
		r.Post("/rooms/{roomID}/members", h.addMember)
		r.Delete("/rooms/{roomID}/members/{actorID}", h.removeMember)

		r.Get("/notifications", h.listNotifications)
		r.Post("/notifications/read-all", h.markAllNotificationsRead)
		r.Post("/notifications/{notificationID}/read", h.markNotificationRead)

		r.Get("/rooms/{roomID}/messages", h.listMessages)
		r.Post("/rooms/{roomID}/messages", h.postMessage)
		r.Patch("/messages/{messageID}", h.updateMessage)
		r.Delete("/messages/{messageID}", h.deleteMessage)
	})
}

// ---- wire shapes ----------------------------------------------------------

type roomDTO struct {
	ID        uuid.UUID  `json:"id"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name"`
	ThreadID  *uuid.UUID `json:"thread_id"`
	CreatedBy uuid.UUID  `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	// Role is the caller's role in the room, or null if they are not a member.
	Role *string `json:"role"`
	// PeerID is the other member of a direct room, which is what a client
	// labels the room with, since a direct room has no name of its own.
	PeerID *uuid.UUID `json:"peer_id,omitempty"`
}

type messageDTO struct {
	ID       int64     `json:"id"`
	RoomID   uuid.UUID `json:"room_id"`
	AuthorID uuid.UUID `json:"author_id"`
	// Body is empty when Deleted is true.
	Body      string     `json:"body"`
	Deleted   bool       `json:"deleted"`
	CreatedAt time.Time  `json:"created_at"`
	EditedAt  *time.Time `json:"edited_at"`
}

// memberEvent is the payload of member.joined and member.left.
type memberEvent struct {
	RoomID  uuid.UUID `json:"room_id"`
	ActorID uuid.UUID `json:"actor_id"`
	Role    string    `json:"role,omitempty"`
}

func toRoomDTO(room models.Room, caller uuid.UUID, role string) roomDTO {
	dto := roomDTO{
		ID: room.ID, Kind: room.Kind, Name: room.Name, ThreadID: room.ThreadID,
		CreatedBy: room.CreatedBy, CreatedAt: room.CreatedAt,
	}
	if role != "" {
		dto.Role = &role
	}
	if room.DMKey != nil {
		dto.PeerID = dmPeer(*room.DMKey, caller)
	}
	return dto
}

func toMessageDTO(m models.Message) messageDTO {
	dto := messageDTO{
		ID: m.ID, RoomID: m.RoomID, AuthorID: m.AuthorID,
		Body: m.Body, CreatedAt: m.CreatedAt, EditedAt: m.EditedAt,
	}
	if m.DeletedAt != nil {
		dto.Body, dto.Deleted = "", true
	}
	return dto
}

// ---- direct rooms ---------------------------------------------------------

// dmKey names the direct room between two actors. The two IDs are ordered so
// that either of them asking yields the same key.
func dmKey(a, b uuid.UUID) string {
	x, y := a.String(), b.String()
	if x > y {
		x, y = y, x
	}
	return x + ":" + y
}

// dmPeer returns the member of a direct room who is not caller, or nil if
// caller is not one of the two.
func dmPeer(key string, caller uuid.UUID) *uuid.UUID {
	x, y, ok := strings.Cut(key, ":")
	if !ok {
		return nil
	}
	other := y
	switch caller.String() {
	case x:
	case y:
		other = x
	default:
		return nil
	}
	if id, err := uuid.Parse(other); err == nil {
		return &id
	}
	return nil
}

// ---- shared helpers -------------------------------------------------------

// roleIn returns the actor's role in a room, or "" if they are not a member.
func (h *Handler) roleIn(ctx context.Context, roomID, actorID uuid.UUID) (string, error) {
	var member models.RoomMember
	err := h.DB.WithContext(ctx).
		Select("role").
		Where("room_id = ? AND actor_id = ?", roomID, actorID).
		Take(&member).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	return member.Role, err
}

// access is a room together with what the caller is to it.
type access struct {
	room models.Room
	// role is the caller's role, "" if they are not a member.
	role      string
	moderator bool
}

func (a access) member() bool { return a.role != "" }

// canRead reports whether the caller may see the room's members and history.
// Public rooms are readable before joining, so a person can look before they
// leap; private and direct rooms are readable by their members only.
func (a access) canRead() bool {
	return a.member() || a.moderator || a.room.Kind == models.KindPublic
}

// loadRoom fetches the room named in the URL and the caller's standing in it,
// writing the 400 or 404 itself and reporting false when it has.
//
// A private or direct room the caller is not in is reported as not found
// rather than forbidden: a 403 would confirm that the room exists, which for
// a direct room is the fact that two particular people are talking.
func (h *Handler) loadRoom(w http.ResponseWriter, r *http.Request) (access, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "roomID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid room id")
		return access{}, false
	}

	var room models.Room
	err = h.DB.WithContext(r.Context()).Where("id = ?", id).Take(&room).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "room not found")
		return access{}, false
	}
	if err != nil {
		httpx.ServerError(w, "loading room", err)
		return access{}, false
	}

	caller := actor(r)
	role, err := h.roleIn(r.Context(), room.ID, caller.ID)
	if err != nil {
		httpx.ServerError(w, "loading membership", err)
		return access{}, false
	}

	a := access{room: room, role: role, moderator: caller.Can(models.PermModerate)}
	if !a.canRead() {
		httpx.WriteError(w, http.StatusNotFound, "room not found")
		return access{}, false
	}
	return a, true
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
// an actor chat has forgotten; see migration 000002_forgotten_actors.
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

// refuseForgotten answers a write the database turned away because it named
// a forgotten actor, and reports whether it did. If the actor is the caller,
// their token was deleted after this request was verified, and they get the
// answer auth would now give. If it is someone they named, that actor no
// longer exists.
func refuseForgotten(w http.ResponseWriter, r *http.Request, err error) bool {
	id, gone := forgottenActor(err)
	if !gone {
		return false
	}
	if id == actor(r).ID {
		authn.WriteError(w, authn.ErrInvalidToken)
	} else {
		httpx.WriteError(w, http.StatusBadRequest, "that actor no longer exists")
	}
	return true
}

// actorExists asks auth whether target names a token, and answers the request
// itself when it does not or when auth cannot say. A member being added and a
// direct room's peer are IDs somebody typed: stored unchecked, a mistake
// would be a member nobody is, who can never act or be told apart from a real
// one. A token deleted after this check is still caught, by the trigger
// refuseForgotten reports.
func (h *Handler) actorExists(w http.ResponseWriter, r *http.Request, target uuid.UUID) bool {
	exists, err := h.Verifier.TokenExists(r.Context(), target)
	switch {
	case err != nil:
		if r.Context().Err() == nil {
			authn.WriteError(w, err)
		}
		return false
	case !exists:
		httpx.WriteError(w, http.StatusBadRequest, "that actor does not exist")
		return false
	}
	return true
}

// roomTopic carries everything that happens in a room; actorTopic carries
// what is addressed to one person, whichever rooms they are in.
func roomTopic(id uuid.UUID) string  { return "room:" + id.String() }
func actorTopic(id uuid.UUID) string { return "actor:" + id.String() }
