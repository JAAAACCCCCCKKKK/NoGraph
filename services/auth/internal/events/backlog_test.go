package events

import (
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/testdb"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// backlog collects c once and returns what it reported: the number of events
// and the oldest one's age, and whether it reported anything at all.
func backlog(t *testing.T, c prometheus.Collector) (events, age float64, reported bool) {
	t.Helper()
	ch := make(chan prometheus.Metric, 4)
	c.Collect(ch)
	close(ch)

	n := 0
	for m := range ch {
		n++
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatalf("reading metric: %v", err)
		}
		switch m.Desc() {
		case backlogEventsDesc:
			events = d.GetGauge().GetValue()
		case backlogAgeDesc:
			age = d.GetGauge().GetValue()
		default:
			t.Errorf("unexpected metric %s", m.Desc())
		}
	}
	if n != 0 && n != 2 {
		t.Fatalf("collected %d metrics, want both or neither", n)
	}
	return events, age, n == 2
}

func TestBacklogReportsWhatIsWaitingAndForHowLong(t *testing.T) {
	db := testdb.New(t)
	c := NewBacklogCollector(db)

	events, age, reported := backlog(t, c)
	if !reported || events != 0 || age != 0 {
		t.Fatalf("empty outbox: events %v, age %v, reported %v; want 0, 0, true", events, age, reported)
	}

	o := NewOutbox(db, &fakePublisher{})
	record(t, db, o, TokenSuspended, uuid.New())
	record(t, db, o, TokenRevoked, uuid.New())
	// One of them as if recorded a minute and a half ago, by the database's
	// clock - the one the collector reads the age by.
	if err := db.Exec(`UPDATE outbox_events SET created_at = now() - interval '90 seconds'
		WHERE id = (SELECT id FROM outbox_events LIMIT 1)`).Error; err != nil {
		t.Fatalf("backdating an event: %v", err)
	}

	events, age, reported = backlog(t, c)
	if !reported || events != 2 {
		t.Fatalf("events %v (reported %v), want 2", events, reported)
	}
	if age < 90 || age > 120 {
		t.Errorf("oldest event age %v, want about 90 seconds", age)
	}
}

// The registry checks what is collected against what is described, which is
// what the metrics listener relies on.
func TestBacklogCollectorRegisters(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewBacklogCollector(testdb.New(t)))
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}
	got := map[string]bool{}
	for _, f := range families {
		got[f.GetName()] = true
	}
	for _, name := range []string{"nograph_outbox_events", "nograph_outbox_oldest_event_age_seconds"} {
		if !got[name] {
			t.Errorf("%s was not gathered; got %v", name, got)
		}
	}
}

// With the database away the backlog is unknown, and saying 0 would say the
// outbox was fine; the collector says nothing instead.
func TestBacklogSaysNothingWithoutTheDatabase(t *testing.T) {
	// Nothing listens on port 1. No ping at open, so the failure is the
	// query's, as it would be for a database that went away later.
	db, err := gorm.Open(postgres.Open("host=127.0.0.1 port=1 user=nobody dbname=nothing sslmode=disable connect_timeout=1"),
		&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("opening: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	if _, _, reported := backlog(t, NewBacklogCollector(db)); reported {
		t.Error("reported a backlog it could not read")
	}
}
