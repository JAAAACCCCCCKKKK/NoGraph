package rpc

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/presence"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxBatch caps how many actors one call may name.
const maxBatch = inbox.MaxRecipients

// NewChatServer builds the gRPC server other NoGraph services call.
func NewChatServer(store *inbox.Store, tracker *presence.Tracker, secret string) *grpc.Server {
	srv := NewServer(secret, chatv1.ChatService_ServiceDesc.ServiceName)
	chatv1.RegisterChatServiceServer(srv, &chatServer{inbox: store, presence: tracker})
	return srv
}

type chatServer struct {
	chatv1.UnimplementedChatServiceServer
	inbox    *inbox.Store
	presence *presence.Tracker
}

// Notify stores a notification in each recipient's inbox and pushes it to
// the sockets they have open, on whichever replicas hold them. It is how the
// forum notifies when it has no broker; with one, the same notification
// arrives through RabbitMQ instead and is stored the same way.
//
// Each call is a notification of its own: unlike one from the broker there
// is no event ID to recognise a retry by, so a caller that retries may store
// it twice. The response says how many recipients were online.
func (s *chatServer) Notify(ctx context.Context, req *chatv1.NotifyRequest) (*chatv1.NotifyResponse, error) {
	ids, err := parseActorIDs(req.GetActorIds())
	if err != nil {
		return nil, err
	}

	n := req.GetNotification()
	_, err = s.inbox.Deliver(ctx, uuid.New(), ids, inbox.Notification{
		Kind: n.GetKind(), Title: n.GetTitle(), Body: n.GetBody(), Link: n.GetLink(),
	}, time.Now())
	switch {
	case errors.Is(err, inbox.ErrInvalid):
		return nil, status.Error(codes.InvalidArgument, err.Error())
	case err != nil:
		log.Printf("rpc: storing notification: %v", err)
		return nil, status.Error(codes.Unavailable, "could not store notification")
	}
	if len(ids) == 0 {
		return &chatv1.NotifyResponse{}, nil
	}

	// Reported after the notification is stored, and best effort: a failure
	// to count must not be reported as a failure to notify.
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
