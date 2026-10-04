package rpc

import (
	"context"
	"log"

	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/presence"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxBatch caps how many actors one call may name.
const maxBatch = 200

// Limits on a notification's text. It is shown to a person, so it is bounded
// like anything else a person is shown.
const (
	maxNotificationTitle = 200
	maxNotificationBody  = 500
	maxNotificationLink  = 500
	maxNotificationKind  = 64
)

// NewChatServer builds the gRPC server other NoGraph services call.
func NewChatServer(hub *realtime.Hub, tracker *presence.Tracker, secret string) *grpc.Server {
	srv := NewServer(secret, chatv1.ChatService_ServiceDesc.ServiceName)
	chatv1.RegisterChatServiceServer(srv, &chatServer{hub: hub, presence: tracker})
	return srv
}

type chatServer struct {
	chatv1.UnimplementedChatServiceServer
	hub      *realtime.Hub
	presence *presence.Tracker
}

// notificationDTO is the payload of the "notification" frame a socket
// receives.
type notificationDTO struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Link  string `json:"link"`
}

// Notify pushes a notification to the recipients' open sockets, on whichever
// replicas hold them. Nothing is stored: a recipient with no socket open
// misses it, and the caller is told how many were online.
func (s *chatServer) Notify(ctx context.Context, req *chatv1.NotifyRequest) (*chatv1.NotifyResponse, error) {
	ids, err := parseActorIDs(req.GetActorIds())
	if err != nil {
		return nil, err
	}

	n := req.GetNotification()
	if n.GetKind() == "" || n.GetTitle() == "" {
		return nil, status.Error(codes.InvalidArgument, "notification needs a kind and a title")
	}
	if len(n.GetKind()) > maxNotificationKind || len(n.GetTitle()) > maxNotificationTitle ||
		len(n.GetBody()) > maxNotificationBody || len(n.GetLink()) > maxNotificationLink {
		return nil, status.Error(codes.InvalidArgument, "notification text is too long")
	}
	if len(ids) == 0 {
		return &chatv1.NotifyResponse{}, nil
	}

	topics := make([]string, 0, len(ids))
	for _, id := range ids {
		topics = append(topics, "actor:"+id.String())
	}
	err = s.hub.PublishTo(ctx, topics, "notification", notificationDTO{
		Kind: n.GetKind(), Title: n.GetTitle(), Body: n.GetBody(), Link: n.GetLink(),
	})
	if err != nil {
		log.Printf("rpc: publishing notification: %v", err)
		return nil, status.Error(codes.Unavailable, "could not publish notification")
	}

	// Reported after the publish, and best effort: the push has gone out, so
	// a failure to count must not be reported as a failure to notify.
	online, err := s.presence.Online(ctx, ids)
	if err != nil {
		log.Printf("rpc: counting online recipients: %v", err)
		return &chatv1.NotifyResponse{}, nil
	}
	return &chatv1.NotifyResponse{OnlineRecipients: int32(len(online))}, nil
}

// GetPresence reports which of the named actors have a socket open.
func (s *chatServer) GetPresence(ctx context.Context, req *chatv1.GetPresenceRequest) (*chatv1.GetPresenceResponse, error) {
	ids, err := parseActorIDs(req.GetActorIds())
	if err != nil {
		return nil, err
	}

	online, err := s.presence.Online(ctx, ids)
	if err != nil {
		log.Printf("rpc: reading presence: %v", err)
		return nil, status.Error(codes.Unavailable, "could not read presence")
	}

	// In request order, so the answer is stable for a given question.
	out := make([]string, 0, len(online))
	for _, id := range ids {
		if online[id] {
			out = append(out, id.String())
		}
	}
	return &chatv1.GetPresenceResponse{OnlineActorIds: out}, nil
}

// parseActorIDs validates a batch of actor IDs, dropping repeats.
func parseActorIDs(raw []string) ([]uuid.UUID, error) {
	if len(raw) > maxBatch {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d actor ids per call", maxBatch)
	}

	seen := make(map[uuid.UUID]bool, len(raw))
	ids := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "actor ids must be UUIDs")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}
