// Package rpc is the gRPC plumbing shared by this service's server and its
// clients: interceptors, the shared-secret check, and dialling peers.
package rpc

import (
	"context"
	"crypto/subtle"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// maxRecvBytes caps an inbound message. The largest legitimate request is a
// batch of 200 actor IDs, which is a few kilobytes.
const maxRecvBytes = 64 << 10

// healthMethodPrefix is exempt from the shared secret: a probe has no
// business holding it, and the health service discloses nothing.
const healthMethodPrefix = "/grpc.health.v1.Health/"

// NewServer builds a gRPC server with the standard interceptors and health
// service. Register the service implementation on the result.
//
// Metrics come first, so that a call that panicked is recorded with the status
// recoverUnary answered it with, and a call refused for want of the secret is
// recorded too.
//
// secret is the shared secret peers must present. Empty disables the check,
// which is acceptable only where the port is reachable by nothing but the
// other NoGraph services.
func NewServer(secret string, serviceNames ...string) *grpc.Server {
	srv := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxRecvBytes),
		grpc.ChainUnaryInterceptor(metrics.UnaryServer, recoverUnary, logUnary, requireSecret(secret)),
	)

	hs := health.NewServer()
	for _, name := range serviceNames {
		hs.SetServingStatus(name, healthpb.HealthCheckResponse_SERVING)
	}
	healthpb.RegisterHealthServer(srv, hs)
	return srv
}

// requireSecret refuses calls that do not carry the shared secret as
// "authorization: Bearer <secret>" metadata.
//
// These RPCs are not user-facing and carry no user token, so without this the
// only thing protecting them is network reachability. That is not enough for
// an RPC that can put text on a person's screen.
func requireSecret(secret string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if secret == "" || strings.HasPrefix(info.FullMethod, healthMethodPrefix) {
			return handler(ctx, req)
		}

		md, _ := metadata.FromIncomingContext(ctx)
		for _, value := range md.Get("authorization") {
			presented, ok := strings.CutPrefix(value, "Bearer ")
			// Constant time, so the comparison does not leak how much of a
			// guess was right.
			if ok && subtle.ConstantTimeCompare([]byte(presented), []byte(secret)) == 1 {
				return handler(ctx, req)
			}
		}
		return nil, status.Error(codes.Unauthenticated, "internal credentials required")
	}
}

// recoverUnary turns a panic in a handler into INTERNAL for that one call
// instead of taking the process down with it.
func recoverUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("rpc: panic in %s: %v\n%s", info.FullMethod, r, debug.Stack())
			err = status.Error(codes.Internal, "internal error")
		}
	}()
	return handler(ctx, req)
}

// logUnary writes one line per call: method, status and duration.
func logUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	log.Printf("grpc %s %s %s", info.FullMethod, status.Code(err), time.Since(start))
	return resp, err
}

// secretCredentials attaches the shared secret to every outgoing call.
type secretCredentials struct{ secret string }

func (c secretCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + c.secret}, nil
}

// RequireTransportSecurity is false because the transport between services is
// plaintext inside the service network. Put a mesh or TLS in front if that
// network is not trusted; the secret is then protected in transit as well.
func (secretCredentials) RequireTransportSecurity() bool { return false }

// Dial opens a client connection to a peer service.
//
// It does not connect: gRPC dials lazily and reconnects on its own, which is
// what lets two services that call each other start in either order. A peer
// that is down surfaces as UNAVAILABLE on the call, not as a startup failure.
//
// secret, when non-empty, is sent with every call. Leave it empty for the
// auth service, whose VerifyToken takes no credential.
//
// Every call is recorded in metrics, retries each as a call of its own.
func Dial(addr, secret string) (*grpc.ClientConn, error) {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(metrics.UnaryClient),
		// Without keepalives a peer that vanished without closing its
		// connection is only noticed when a call times out against it.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
	}
	if secret != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(secretCredentials{secret: secret}))
	}
	return grpc.NewClient(addr, opts...)
}
