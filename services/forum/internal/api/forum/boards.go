package forum

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// slugPattern is what a board slug may be: it appears in URLs and in socket
// topic names, so it is kept to characters that need no escaping in either.
var slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

func (h *Handler) listBoards(w http.ResponseWriter, r *http.Request) {
	var boards []models.Board
	if err := h.DB.WithContext(r.Context()).Order("name").Find(&boards).Error; err != nil {
		httpx.ServerError(w, "listing boards", err)
		return
	}

	out := make([]boardDTO, 0, len(boards))
	for _, b := range boards {
		out = append(out, toBoardDTO(b))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"boards": out})
}

// loadBoard fetches the board named in the URL, writing the 404 itself and
// reporting false when it has.
func (h *Handler) loadBoard(w http.ResponseWriter, r *http.Request) (models.Board, bool) {
	var board models.Board
	err := h.DB.WithContext(r.Context()).Where("slug = ?", chi.URLParam(r, "slug")).Take(&board).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "board not found")
		return board, false
	}
	if err != nil {
		httpx.ServerError(w, "loading board", err)
		return board, false
	}
	return board, true
}

func (h *Handler) getBoard(w http.ResponseWriter, r *http.Request) {
	board, ok := h.loadBoard(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toBoardDTO(board))
}

type createBoardRequest struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// createBoard is moderator-only: boards are the forum's structure, not its
// content.
func (h *Handler) createBoard(w http.ResponseWriter, r *http.Request) {
	caller := actor(r)
	if !caller.Can(models.PermModerate) {
		httpx.WriteError(w, http.StatusForbidden, "this token lacks the forum.moderate permission")
		return
	}

	var req createBoardRequest
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	if !slugPattern.MatchString(req.Slug) {
		httpx.WriteError(w, http.StatusBadRequest,
			"slug must be 1-40 lowercase letters, digits or hyphens, and must not start or end with a hyphen")
		return
	}
	name, ok := cleanText(req.Name, 80)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "name must be 1-80 characters")
		return
	}
	description := strings.TrimSpace(req.Description)
	if len(description) > 2000 {
		httpx.WriteError(w, http.StatusBadRequest, "description must be at most 2000 bytes")
		return
	}

	board := models.Board{Slug: req.Slug, Name: name, Description: description, CreatedBy: caller.ID}
	if err := h.DB.WithContext(r.Context()).Create(&board).Error; err != nil {
		if isUniqueViolation(err) {
			httpx.WriteError(w, http.StatusConflict, "a board with this slug already exists")
			return
		}
		httpx.ServerError(w, "creating board", err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toBoardDTO(board))
}
