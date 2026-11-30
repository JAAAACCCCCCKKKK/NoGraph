package forum

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/authn"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/chat/v1"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// displayNamePattern allows letters and digits of any script, joined by single
// spaces, dots, hyphens or underscores. No leading, trailing or doubled
// separators, so two names cannot differ only in whitespace a reader cannot
// see.
var displayNamePattern = regexp.MustCompile(`^[\p{L}\p{N}]+(?:[ ._-][\p{L}\p{N}]+)*$`)

type profileDTO struct {
	ActorID     uuid.UUID `json:"actor_id"`
	DisplayName string    `json:"display_name"`
	CreatedAt   time.Time `json:"created_at"`
	// Online is null when the chat service, which owns presence, is not
	// configured or did not answer. Null is "unknown", not "offline".
	Online *bool `json:"online,omitempty"`
}

func toProfileDTO(p models.Profile) profileDTO {
	return profileDTO{ActorID: p.ActorID, DisplayName: p.DisplayName, CreatedAt: p.CreatedAt}
}

func (h *Handler) getMyProfile(w http.ResponseWriter, r *http.Request) {
	var profile models.Profile
	err := h.DB.WithContext(r.Context()).Where("actor_id = ?", actor(r).ID).Take(&profile).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "this token has no profile yet; PUT /profiles/me to create one")
		return
	}
	if err != nil {
		httpx.ServerError(w, "loading profile", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProfileDTO(profile))
}

type putProfileRequest struct {
	DisplayName string `json:"display_name"`
}

// putMyProfile creates or replaces the caller's profile. PUT rather than
// POST and PATCH: there is exactly one profile per actor and one field in
// it, so "make it this" is the whole operation.
func (h *Handler) putMyProfile(w http.ResponseWriter, r *http.Request) {
	var req putProfileRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	if n := len([]rune(name)); n < 2 || n > 40 || !displayNamePattern.MatchString(name) {
		httpx.WriteError(w, http.StatusBadRequest,
			"display_name must be 2-40 letters or digits, optionally separated by single spaces, dots, hyphens or underscores")
		return
	}

	profile := models.Profile{ActorID: actor(r).ID, DisplayName: name}
	err := h.DB.WithContext(r.Context()).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "actor_id"}},
			DoUpdates: clause.Assignments(map[string]any{"display_name": name, "updated_at": gorm.Expr("now()")}),
		}, clause.Returning{}).
		Create(&profile).Error
	if err != nil {
		if isUniqueViolation(err) {
			httpx.WriteError(w, http.StatusConflict, "that display name is taken")
			return
		}
		if _, gone := forgottenActor(err); gone {
			// The token was deleted after this request was verified, and the
			// forum has already forgotten it. The answer auth would now give.
			authn.WriteError(w, authn.ErrInvalidToken)
			return
		}
		httpx.ServerError(w, "saving profile", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProfileDTO(profile))
}

// ForgetActor removes what the forum keeps about an actor whose token has been
// deleted: their profile, and with it their hold on a display name, which
// someone else may then take. Their threads and posts stay - other people
// replied to them - and show no name from now on, as an author who never set
// a profile does.
//
// The actor is also recorded as forgotten, and from then on the database
// refuses to write a profile for it. That covers a request the token made
// just before it was deleted that reaches the database only now; the actor's
// lock, taken first and held to the commit, makes sure such a request either
// finishes before this removal or sees the record (migration
// 000002_forgotten_actors).
//
// It runs once for each token.deleted event, at least once, so it is safe to
// repeat: an actor already forgotten is nothing to do.
func (h *Handler) ForgetActor(ctx context.Context, actor uuid.UUID) error {
	var removed int64
	err := h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT lock_actor(?)", actor).Error; err != nil {
			return err
		}
		if err := tx.Exec(
			"INSERT INTO forgotten_actors (actor_id) VALUES (?) ON CONFLICT DO NOTHING", actor,
		).Error; err != nil {
			return err
		}
		res := tx.Where("actor_id = ?", actor).Delete(&models.Profile{})
		removed = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("forgetting %s: %w", actor, err)
	}
	if removed > 0 {
		log.Printf("forum: removed the profile of deleted token %s", actor)
	}
	return nil
}

func (h *Handler) getProfile(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "actorID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid actor id")
		return
	}

	var profile models.Profile
	err = h.DB.WithContext(r.Context()).Where("actor_id = ?", id).Take(&profile).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "profile not found")
		return
	}
	if err != nil {
		httpx.ServerError(w, "loading profile", err)
		return
	}

	out := toProfileDTO(profile)
	out.Online = h.online(r.Context(), id)
	httpx.WriteJSON(w, http.StatusOK, out)
}

// online asks the chat service whether an actor has a socket open. It returns
// nil when that cannot be known, so the profile is still served: presence
// decorates the answer and must not be able to fail it.
func (h *Handler) online(ctx context.Context, id uuid.UUID) *bool {
	if h.Chat == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()

	resp, err := h.Chat.GetPresence(ctx, &chatv1.GetPresenceRequest{ActorIds: []string{id.String()}})
	if err != nil {
		log.Printf("forum: asking chat for presence: %v", err)
		return nil
	}
	online := len(resp.GetOnlineActorIds()) > 0
	return &online
}
