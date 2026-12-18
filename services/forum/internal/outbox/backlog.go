package outbox

import (
	"context"
	"database/sql"
	"log"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"gorm.io/gorm"
)

// backlogTimeout bounds the query behind one scrape. It is well inside
// Prometheus's own scrape timeout, so a slow database costs these two metrics
// rather than the whole scrape.
const backlogTimeout = 2 * time.Second

var (
	backlogEventsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(metrics.Namespace, "outbox", "events"),
		"Events recorded and not yet confirmed by the broker. Every replica reports the same table.",
		nil, nil,
	)
	backlogAgeDesc = prometheus.NewDesc(
		prometheus.BuildFQName(metrics.Namespace, "outbox", "oldest_event_age_seconds"),
		"How long the oldest event in the outbox has been waiting, or 0 when it is empty.",
		nil, nil,
	)
)

// BacklogCollector reports the outbox's backlog whenever Prometheus asks, read
// from the table itself: how many events are waiting, and how long the oldest
// has. Counting in the relay instead would miss what another replica recorded,
// and would stop counting with a relay that has stalled, which is when it
// matters.
//
// Register it for as long as the database is open, and only where there is an
// outbox (AMQP_URL is set): without one nothing is recorded, and an empty
// outbox would read as a healthy one.
type BacklogCollector struct {
	db *gorm.DB
}

// NewBacklogCollector returns a collector reading the outbox in db.
func NewBacklogCollector(db *gorm.DB) *BacklogCollector {
	return &BacklogCollector{db: db}
}

// Describe implements prometheus.Collector.
func (c *BacklogCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- backlogEventsDesc
	ch <- backlogAgeDesc
}

// Collect implements prometheus.Collector. A query that fails leaves both
// metrics out of the scrape: a stale or invented number would say the outbox
// was fine.
func (c *BacklogCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), backlogTimeout)
	defer cancel()

	// The age is worked out by the database, from its own clock, which is
	// the one created_at was written by.
	var row struct {
		Events int64
		Age    sql.NullFloat64
	}
	err := c.db.WithContext(ctx).Raw(
		`SELECT count(*) AS events, EXTRACT(EPOCH FROM now() - min(created_at))::float8 AS age FROM outbox_events`,
	).Scan(&row).Error
	if err != nil {
		log.Printf("outbox: reading the backlog for metrics: %v", err)
		return
	}
	ch <- prometheus.MustNewConstMetric(backlogEventsDesc, prometheus.GaugeValue, float64(row.Events))
	ch <- prometheus.MustNewConstMetric(backlogAgeDesc, prometheus.GaugeValue, max(row.Age.Float64, 0))
}
