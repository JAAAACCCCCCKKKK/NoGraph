// Package metrics is what this service tells Prometheus about itself: the
// metrics the other packages record, the HTTP and gRPC instrumentation that
// records the ones about requests, and the listener Prometheus reads them all
// from.
//
// That listener is a port of its own (METRICS_PORT), never the public one.
// Everything on the public port is published to the internet through the
// ingress, and which routes are called, how often and how slowly is nobody's
// business outside the cluster.
//
// Every metric is in Prometheus's default registry, beside the Go runtime's
// and the process's own, and is registered when this package is loaded. The
// variables below are the catalogue; each says where it is recorded.
package metrics

import (
	"net/http"
	"runtime"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Namespace prefixes every metric this service defines, so none can be
// mistaken for one a library or another exporter reports.
const Namespace = "nograph"

var buildInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: Namespace,
	Name:      "build_info",
	Help:      "Always 1. Its labels say which build this process is: version as stamped into the binary, and the Go release that compiled it.",
}, []string{"version", "go_version"})

// SetBuildInfo records which build this process is. version is the one the
// health endpoints report.
func SetBuildInfo(version string) {
	buildInfo.WithLabelValues(version, runtime.Version()).Set(1)
}

// WebSocket connections, recorded by internal/realtime.
var (
	WebSocketConnections = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: "websocket",
		Name:      "connections",
		Help:      "Authenticated sockets open on this replica.",
	})

	WebSocketDisconnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "websocket",
		Name:      "disconnects_total",
		Help:      "Authenticated sockets that have closed, by the close code this side gave: 1000 the client left or the server stopped, 1001 the connection failed (a write or a ping), 1003 a binary frame, 1008 a client that could not keep up, 1011 the session could not be opened, 1013 auth unreachable for too long, 4401 a token that no longer exists, 4403 one suspended or revoked.",
	}, []string{"code"})
)

// Rate limiting, recorded by internal/api/ratelimit.
var (
	RateLimitRejections = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "ratelimit",
		Name:      "rejections_total",
		Help:      "Requests refused with 429 because their key had spent its budget, by the limiter's scope (default is the per-IP one every route shares).",
	}, []string{"scope"})

	RateLimitErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "ratelimit",
		Name:      "errors_total",
		Help:      "Requests let through unmetered because Redis could not be asked, by the limiter's scope.",
	}, []string{"scope"})
)

// The outbox relay, recorded by internal/outbox. Its backlog is reported by
// outbox.BacklogCollector, which reads it from the database when scraped.
var (
	OutboxPublished = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "outbox",
		Name:      "published_total",
		Help:      "Events the broker confirmed, after which they are removed from the outbox.",
	})

	OutboxPublishFailures = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "outbox",
		Name:      "publish_failures_total",
		Help:      "Attempts to publish an event that failed. The event stays in the outbox and is sent again.",
	})
)

// The AMQP consumers, recorded by internal/events. A consumer is named by its
// queue; token-events is each replica's own queue of auth's token events.
var (
	AMQPConsumerUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: "amqp",
		Name:      "consumer_up",
		Help:      "1 while the consumer is subscribed to its queue, 0 while it is reconnecting.",
	}, []string{"consumer"})

	AMQPMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "amqp",
		Name:      "messages_total",
		Help:      "Messages consumed, by consumer and what became of them: acked once handled, retried to be handed back later, dead_lettered when given up on, handled or dropped (malformed) for token events.",
	}, []string{"consumer", "outcome"})
)

// NewServer returns the server for the metrics listener: /metrics, and
// nothing else. Start it with Serve on a listener of its own, and stop it with
// Shutdown.
func NewServer() *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{
		// A collector that fails - the outbox backlog while the database is
		// away - leaves its own metrics out rather than failing the scrape,
		// which would hide everything else as well.
		ErrorHandling: promhttp.ContinueOnError,
	}))
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
}
