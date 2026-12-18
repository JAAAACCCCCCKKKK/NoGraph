package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// Recorded by UnaryServer. The method is the full gRPC name,
// /package.Service/Method.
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
