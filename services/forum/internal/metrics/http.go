package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Recorded by HTTP.
var (
	HTTPRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: "http",
		Name:      "requests_total",
		Help:      "HTTP requests served, by method, route template and status code. A request that matched no route - no such path, or no such method on it - has route \"unmatched\".",
	}, []string{"method", "route", "code"})

	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace,
		Subsystem: "http",
		Name:      "request_duration_seconds",
		Help:      "How long HTTP requests took, by method and route template. Upgraded WebSockets are left out: their request lasts as long as the socket.",
		Buckets:   prometheus.DefBuckets,
	}, []string{"method", "route"})
)

// unmatched is the route of a request that matched none - no such path, or
// no such method on it - so that what a scanner makes up cannot add a series
// per path it tries.
const unmatched = "unmatched"

// HTTP records every request the router serves: a count by method, route and
// status code, and how long it took.
//
// Mount it on the root router, before anything that can answer a request
// itself, such as the rate limiter: chi knows the route a request took only
// once it has been routed, and this reads it after the rest of the chain has
// returned. The route is the template - /threads/{id}, never the path - so
// the number of series is bounded by the routes the service has.
func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)

		code := ww.Status()
		if code == 0 {
			// Nothing was written; net/http answers 200 for the handler.
			code = http.StatusOK
		}
		method, route := methodLabel(r.Method), routeLabel(r)
		HTTPRequests.WithLabelValues(method, route, strconv.Itoa(code)).Inc()
		if code != http.StatusSwitchingProtocols {
			HTTPDuration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
		}
	})
}

// routeLabel is the template of the route r took, or unmatched.
func routeLabel(r *http.Request) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		if pattern := rctx.RoutePattern(); pattern != "" {
			return pattern
		}
	}
	return unmatched
}

// methodLabel passes the standard methods through and folds anything else
// into OTHER: the method is whatever the client sent, and must not be able to
// make up series either.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	}
	return "OTHER"
}
