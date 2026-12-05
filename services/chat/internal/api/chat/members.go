package chat

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/models"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/forum/v1"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	// maxMembersListed caps a member listing.
	maxMembersListed = 1000
	// profileBatch is the most actors the forum will name in one call.
	profileBatch = 200
)

type memberDTO struct {
	ActorID  uuid.UUID `json:"actor_id"`
	Role     string    `json:"role"`
	JoinedAt time.Time `json:"joined_at"`
	// DisplayName comes from the forum service, which is where a person sets
	// one. Null when they have not, or when the forum could not be asked.
	DisplayName *string `json:"display_name"`
	// Online is omitted when presence could not be read: unknown, not offline.
	Online *bool `json:"online,omitempty"`
}

// listMembers returns a room's members, decorated with the display name each
// has set in the forum and whether they are online.
//
// Messages carry only an author ID. This listing is where a client turns
// those IDs into names, once per room rather than once per message.
func (h *Handler) listMembers(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}

	var members []models.RoomMember
	if err := h.DB.WithContext(r.Context()).
		Where("room_id = ?", a.room.ID).
		Order("joined_at, actor_id").
		Limit(maxMembersListed).
		Find(&members).Error; err != nil {
		httpx.ServerError(w, "listing members", err)
		return
	}

	ids := make([]uuid.UUID, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.ActorID)
	}
	names := h.displayNames(r.Context(), ids)
	online, err := h.Presence.Online(r.Context(), ids)
	if err != nil {
		// Presence decorates the list; losing it must not lose the list.
		log.Printf("chat: reading presence: %v", err)
		online = nil
	}

	out := make([]memberDTO, 0, len(members))
	for _, m := range members {
		dto := memberDTO{ActorID: m.ActorID, Role: m.Role, JoinedAt: m.JoinedAt}
		if name, ok := names[m.ActorID]; ok {
			dto.DisplayName = &name
		}
		if online != nil {
			isOnline := online[m.ActorID]
			dto.Online = &isOnline
		}
		out = append(out, dto)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"members": out})
}

// displayNames asks the forum what a set of actors call themselves. It fails
// soft: on any error the names gathered so far are returned and the rest are
// simply absent, because a member list with IDs is still a member list.
func (h *Handler) displayNames(ctx context.Context, ids []uuid.UUID) map[uuid.UUID]string {
	names := make(map[uuid.UUID]string, len(ids))
	if h.Forum == nil || len(ids) == 0 {
		return names
	}

	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()

	for start := 0; start < len(ids); start += profileBatch {
		batch := ids[start:min(start+profileBatch, len(ids))]
		req := &forumv1.GetProfilesRequest{ActorIds: make([]string, 0, len(batch))}
		for _, id := range batch {
			req.ActorIds = append(req.ActorIds, id.String())
		}

		resp, err := h.Forum.GetProfiles(ctx, req)
		if err != nil {
			log.Printf("chat: asking forum for display names: %v", err)
			return names
		}
		for _, p := range resp.GetProfiles() {
			if id, err := uuid.Parse(p.GetActorId()); err == nil {
				names[id] = p.GetDisplayName()
			}
		}
	}
	return names
}

type addMemberRequest struct {
	ActorID string `json:"actor_id"`
}

// addMember lets a room's owner bring someone in. It is the only way into a
// private room.
func (h *Handler) addMember(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	if a.room.Kind == models.KindDirect {
		httpx.WriteError(w, http.StatusBadRequest, "direct rooms have a fixed membership")
		return
	}
	if a.role != models.RoleOwner {
		httpx.WriteError(w, http.StatusForbidden, "only the room's owner may add members")
		return
	}

	var req addMemberRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	target, err := uuid.Parse(req.ActorID)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid actor_id")
		return
	}
	if !h.actorExists(w, r, target) {
		return
	}

	added, err := h.insertMember(r.Context(), a.room.ID, target)
	if err != nil {
		if refuseForgotten(w, r, err) {
			return
		}
		httpx.ServerError(w, "adding member", err)
		return
	}
	if added {
		h.Hub.Emit(r.Context(), roomTopic(a.room.ID), "member.joined",
			memberEvent{RoomID: a.room.ID, ActorID: target, Role: models.RoleMember})
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeMember takes someone out of a room. The owner may remove anyone from
// their room, a moderator may remove anyone from any room, and anyone may
// remove themselves.
func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	a, ok := h.loadRoom(w, r)
	if !ok {
		return
	}
	target, err := uuid.Parse(chi.URLParam(r, "actorID"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid actor id")
		return
	}

	if target != actor(r).ID && a.role != models.RoleOwner && !a.moderator {
		httpx.WriteError(w, http.StatusForbidden, "only the room's owner or a moderator may remove another member")
		return
	}
	h.removeFromRoom(w, r, a, target)
}
