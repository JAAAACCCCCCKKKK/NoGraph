package rpc

import (
	"context"
	"errors"
	"log"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/forum/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

// maxBatch caps how many actors one call may ask about, so a single request
// cannot become an arbitrarily large IN list.
const maxBatch = 200

// NewForumServer builds the gRPC server other NoGraph services call.
func NewForumServer(db *gorm.DB, secret string) *grpc.Server {
	srv := NewServer(secret, forumv1.ForumService_ServiceDesc.ServiceName)
	forumv1.RegisterForumServiceServer(srv, &forumServer{db: db})
	return srv
}

type forumServer struct {
	forumv1.UnimplementedForumServiceServer
	db *gorm.DB
}

// GetThread describes one live thread. A deleted thread is NOT_FOUND, the
// same answer REST gives: a caller attaching something to a thread must not
// be able to attach it to one that is gone.
func (s *forumServer) GetThread(ctx context.Context, req *forumv1.GetThreadRequest) (*forumv1.GetThreadResponse, error) {
	id, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "id must be a UUID")
	}

	var row struct {
		models.Thread
		BoardSlug string
	}
	err = s.db.WithContext(ctx).
		Table("threads").
		Select("threads.*, boards.slug AS board_slug").
		Joins("JOIN boards ON boards.id = threads.board_id").
		Where("threads.id = ? AND threads.deleted_at IS NULL", id).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, status.Error(codes.NotFound, "thread not found")
	}
	if err != nil {
		log.Printf("rpc: loading thread: %v", err)
		return nil, status.Error(codes.Internal, "could not load thread")
	}

	return &forumv1.GetThreadResponse{Thread: &forumv1.Thread{
		Id:        row.ID.String(),
		BoardSlug: row.BoardSlug,
		Title:     row.Title,
		AuthorId:  row.AuthorID.String(),
		Locked:    row.Locked,
		CreatedAt: timestamppb.New(row.CreatedAt),
	}}, nil
}

// GetProfiles returns the display names held for a set of actors. Actors with
// no profile are absent from the response rather than an error: the caller is
// decorating a list, and most of it should still be decorated.
func (s *forumServer) GetProfiles(ctx context.Context, req *forumv1.GetProfilesRequest) (*forumv1.GetProfilesResponse, error) {
	if len(req.GetActorIds()) > maxBatch {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d actor ids per call", maxBatch)
	}

	ids := make([]uuid.UUID, 0, len(req.GetActorIds()))
	for _, raw := range req.GetActorIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "actor ids must be UUIDs")
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return &forumv1.GetProfilesResponse{}, nil
	}

	var profiles []models.Profile
	if err := s.db.WithContext(ctx).
		Select("actor_id", "display_name").
		Where("actor_id IN ?", ids).
		Find(&profiles).Error; err != nil {
		log.Printf("rpc: loading profiles: %v", err)
		return nil, status.Error(codes.Internal, "could not load profiles")
	}

	out := make([]*forumv1.Profile, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, &forumv1.Profile{ActorId: p.ActorID.String(), DisplayName: p.DisplayName})
	}
	return &forumv1.GetProfilesResponse{Profiles: out}, nil
}
