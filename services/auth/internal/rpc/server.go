// Package rpc is the gRPC surface: what other NoGraph services ask this one.
// It owns no logic of its own. Each method translates a request into the same
// call the HTTP handler makes and translates the outcome into a status code,
// so the two transports cannot give different answers.
package rpc

import (
	"context"
	"errors"
	"log"
	"runtime/debug"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/auth/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// maxRecvBytes caps an inbound message. The requests this service accepts
// carry one 64-character hash or one UUID, so gRPC's 4 MiB default would be
// four megabytes of allowance for nothing.
const maxRecvBytes = 4 << 10

// Verifier resolves a token hash and says whether a token ID exists.
// *auth.Handler is the implementation; the interface is what lets this package
// be tested without a database.
type Verifier interface {
	VerifyHash(ctx context.Context, hash string) (auth.VerifyResult, error)
	TokenExists(ctx context.Context, id uuid.UUID) (bool, error)
}

// NewServer builds the gRPC server with AuthService and the standard health
// service registered.
//
// There is deliberately no authentication interceptor. VerifyToken is
// unauthenticated for the same reason POST /auth/verify is: a caller must
// already hold the hash, and requiring a credential to ask about one would
// mean every downstream service needed a token of its own before it could
// check anybody else's. Unlike the HTTP route this listener is not rate
// limited either, so it must not be published beyond the internal network.
func NewServer(v Verifier) *grpc.Server {
	srv := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxRecvBytes),
		// Metrics first, so a call that panicked is counted with the status
		// recoverUnary answered it with.
		grpc.ChainUnaryInterceptor(metrics.UnaryServer, recoverUnary, logUnary),
	)
	authv1.RegisterAuthServiceServer(srv, &authServer{verifier: v})

	// Serving as soon as it is listening: readiness of the dependencies is
	// /readyz's job, and a verify that cannot reach them answers INTERNAL.
	hs := health.NewServer()
	hs.SetServingStatus(authv1.AuthService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, hs)

	return srv
}

type authServer struct {
	authv1.UnimplementedAuthServiceServer
	verifier Verifier
}

// VerifyToken is POST /auth/verify over gRPC. A suspended or revoked token is
// an OK response with usable false rather than PERMISSION_DENIED, so the body
// naming the actor travels the ordinary way instead of in error details.
func (s *authServer) VerifyToken(ctx context.Context, req *authv1.VerifyTokenRequest) (*authv1.VerifyTokenResponse, error) {
	result, err := s.verifier.VerifyHash(ctx, req.GetHash())
	switch {
	case errors.Is(err, auth.ErrMalformedHash):
		return nil, status.Error(codes.InvalidArgument, "hash must be a hex-encoded SHA-256 digest of the token")
	case errors.Is(err, auth.ErrNoSuchToken):
		return nil, status.Error(codes.NotFound, "no token matches this hash")
	case err != nil:
		// The cause names hosts and queries; it goes to the log, not the wire.
		log.Printf("rpc: verifying token: %v", err)
		return nil, status.Error(codes.Internal, "could not verify token")
	}

	return &authv1.VerifyTokenResponse{
		Id:          result.ID.String(),
		Usable:      result.Usable,
		Permissions: result.Permissions,
	}, nil
}

// TokenExists answers whether a token ID names a token, for a service about
// to record an actor someone else named. Unauthenticated like VerifyToken: an
// ID is no secret - it is the actor ID every other service shows - and saying
// whether it exists tells the caller nothing it could act with.
func (s *authServer) TokenExists(ctx context.Context, req *authv1.TokenExistsRequest) (*authv1.TokenExistsResponse, error) {
	id, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "id must be a UUID")
	}
	exists, err := s.verifier.TokenExists(ctx, id)
	if err != nil {
		log.Printf("rpc: looking up token %s: %v", id, err)
		return nil, status.Error(codes.Internal, "could not look up token")
	}
	return &authv1.TokenExistsResponse{Exists: exists}, nil
}

// recoverUnary turns a panic in a handler into INTERNAL for that one call
// instead of taking the process, and every other in-flight request, with it.
func recoverUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("rpc: panic in %s: %v\n%s", info.FullMethod, r, debug.Stack())
			err = status.Error(codes.Internal, "internal error")
		}
	}()
	return handler(ctx, req)
}

// logUnary writes one line per call: method, status and duration. Never the
// request, which here is a token hash.
func logUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	log.Printf("grpc %s %s %s", info.FullMethod, status.Code(err), time.Since(start))
	return resp, err
}
