package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// Recorded by UnaryServer and UnaryClient. The method is the full gRPC name,
// /package.Service/Method, which also says which peer a client call went to.
var (
	GRPCServerHandled = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "grpc_server",
		Name:      "handled_total",
		Help:      "gRPC calls this service answered, by method and status code.",
	}, []string{"method", "code"})

	GRPCServerDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace,
		Subsystem: "grpc_server",
		Name:      "handling_seconds",
		Help:      "How long this service took to answer gRPC calls, by method.",
		Buckets:   prometheus.DefBuckets,
	}, []string{"method"})

	GRPCClientHandled = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "grpc_client",
		Name:      "handled_total",
		Help:      "gRPC calls this service made to its peers, by method and the status code they ended with. Each retry is a call of its own.",
	}, []string{"method", "code"})

	GRPCClientDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace,
		Subsystem: "grpc_client",
		Name:      "handling_seconds",
		Help:      "How long this service's gRPC calls to its peers took, by method.",
		Buckets:   prometheus.DefBuckets,
	}, []string{"method"})
)

// UnaryServer records each call the server answers. Chain it first, ahead of
// the interceptor that recovers from panics, so a call that panicked is
// recorded with the status it was answered with.
func UnaryServer(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	GRPCServerHandled.WithLabelValues(info.FullMethod, status.Code(err).String()).Inc()
	GRPCServerDuration.WithLabelValues(info.FullMethod).Observe(time.Since(start).Seconds())
	return resp, err
}

// UnaryClient records each call a client connection makes.
func UnaryClient(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	start := time.Now()
	err := invoker(ctx, method, req, reply, cc, opts...)
	GRPCClientHandled.WithLabelValues(method, status.Code(err).String()).Inc()
	GRPCClientDuration.WithLabelValues(method).Observe(time.Since(start).Seconds())
	return err
}
