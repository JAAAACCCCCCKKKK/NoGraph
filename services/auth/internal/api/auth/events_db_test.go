package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	eventsv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/events/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// eventServer is dbServer with token events switched on. The outbox is never
// run, so whatever a handler records stays in the table for the test to read;
// relaying is internal/events' business and is tested there.
func eventServer(t *testing.T) (*Handler, *gorm.DB) {
	t.Helper()

	s, db := dbServer(t)
	s.Events = events.NewOutbox(db, nil)
	return s, db
}

// recordedEvents returns what the handlers have written to the outbox, oldest
// first, checking each row's routing key against the event it carries.
func recordedEvents(t *testing.T, db *gorm.DB) []*eventsv1.TokenEvent {
	t.Helper()

	var rows []struct {
		RoutingKey string
		Payload    []byte
	}
	if err := db.Raw(`SELECT routing_key, payload FROM outbox_events ORDER BY created_at, id`).
		Scan(&rows).Error; err != nil {
		t.Fatalf("reading the outbox: %v", err)
	}

	keys := map[eventsv1.TokenEventType]string{
		events.TokenSuspended: "token.suspended",
		events.TokenRevoked:   "token.revoked",
		events.TokenDeleted:   "token.deleted",
	}
	out := make([]*eventsv1.TokenEvent, 0, len(rows))
	for _, row := range rows {
		var event eventsv1.TokenEvent
		if err := proto.Unmarshal(row.Payload, &event); err != nil {
			t.Fatalf("outbox payload is not a TokenEvent: %v", err)
		}
		if row.RoutingKey != keys[event.GetType()] {
			t.Errorf("event of type %v was recorded under %q", event.GetType(), row.RoutingKey)
		}
		out = append(out, &event)
	}
	return out
}

// expectOneEvent asserts the outbox holds exactly one event, of this kind,
// about this token.
func expectOneEvent(t *testing.T, db *gorm.DB, kind eventsv1.TokenEventType, tokenID uuid.UUID) {
	t.Helper()

	got := recordedEvents(t, db)
	if len(got) != 1 {
		t.Fatalf("outbox holds %d event(s), want 1", len(got))
	}
	if got[0].GetType() != kind || got[0].GetTokenId() != tokenID.String() {
		t.Errorf("recorded %v for token %s, want %v for %s",
			got[0].GetType(), got[0].GetTokenId(), kind, tokenID)
	}
}

// Each way a token can be taken away announces itself, once, naming the token
// by its ID - the actor ID the other services key everything on.
func TestTakingATokenAwayRecordsItsEvent(t *testing.T) {
	for _, tc := range []struct {
		action string
		kind   eventsv1.TokenEventType
	}{
		{"suspend", events.TokenSuspended},
		{"revoke", events.TokenRevoked},
	} {
		t.Run(tc.action, func(t *testing.T) {
			s, db := eventServer(t)
			handler := newRouter(s)
			moderator := seedModerator(t, s, db)
			target := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))

			if rec := moderate(t, handler, tc.action, target.ID, moderator); rec.Code != http.StatusOK {
				t.Fatalf("%s = %d (%s)", tc.action, rec.Code, rec.Body.String())
			}
			expectOneEvent(t, db, tc.kind, target.ID)
		})
	}

	t.Run("delete", func(t *testing.T) {
		s, db := eventServer(t)
		handler := newRouter(s)
		user := seedUser(t, db, 5)
		caller := seedToken(t, s, user)
		target := tokenRow(t, db, seedToken(t, s, user))

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+target.ID.String(), caller, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("delete = %d (%s)", rec.Code, rec.Body.String())
		}
		expectOneEvent(t, db, events.TokenDeleted, target.ID)
	})

	t.Run("recovery delete", func(t *testing.T) {
		s, db := eventServer(t)
		handler := newRouter(s)
		user, codes := newAccount(t, s, "600900")
		target := tokenRow(t, db, seedToken(t, s, user))

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens/"+target.ID.String()+"/delete", codes[0]))
		if rec.Code != http.StatusOK {
			t.Fatalf("recovery delete = %d (%s)", rec.Code, rec.Body.String())
		}
		expectOneEvent(t, db, events.TokenDeleted, target.ID)
	})
}

// An event describes a change. A request that changed nothing - a repeat, a
// miss, a refusal - must not announce one, and neither must giving a token
// back.
func TestNoEventIsRecordedWhenNothingWasTakenAway(t *testing.T) {
	s, db := eventServer(t)
	handler := newRouter(s)
	moderator := seedModerator(t, s, db)
	target := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))

	if rec := moderate(t, handler, "suspend", target.ID, moderator); rec.Code != http.StatusOK {
		t.Fatalf("suspend = %d (%s)", rec.Code, rec.Body.String())
	}

	for _, step := range []struct {
		action string
		target uuid.UUID
		want   int
	}{
		{"suspend", target.ID, http.StatusNotFound},  // already suspended
		{"unsuspend", target.ID, http.StatusOK},      // gives the token back
		{"revoke", uuid.New(), http.StatusNotFound},  // no such token
		{"suspend", uuid.New(), http.StatusNotFound}, // no such token
	} {
		if rec := moderate(t, handler, step.action, step.target, moderator); rec.Code != step.want {
			t.Fatalf("%s = %d, want %d (%s)", step.action, rec.Code, step.want, rec.Body.String())
		}
	}

	// A recovery delete aimed at a token that is not there spends no code and
	// deletes nothing, so it has nothing to announce either.
	_, codes := newAccount(t, s, "600901")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens/"+uuid.NewString()+"/delete", codes[0]))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("recovery delete of a missing token = %d (%s)", rec.Code, rec.Body.String())
	}

	expectOneEvent(t, db, events.TokenSuspended, target.ID)
}

// The reason the event is written in the handler's transaction: if it cannot
// be recorded, the change it would have announced must not happen. Otherwise
// a token could be revoked with nobody ever told to drop its sockets.
func TestAChangeIsUndoneWhenItsEventCannotBeRecorded(t *testing.T) {
	s, db := eventServer(t)
	handler := newRouter(s)
	moderator := seedModerator(t, s, db)
	user := seedUser(t, db, 5)
	owner := seedToken(t, s, user)
	target := tokenRow(t, db, seedToken(t, s, user))

	// Take the table away for the length of this test, so that every Record
	// fails. Renamed rather than dropped: the schema is shared by the whole
	// test binary.
	if err := db.Exec(`ALTER TABLE outbox_events RENAME TO outbox_events_hidden`).Error; err != nil {
		t.Fatalf("hiding the outbox: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Exec(`ALTER TABLE outbox_events_hidden RENAME TO outbox_events`).Error; err != nil {
			t.Errorf("restoring the outbox: %v", err)
		}
	})

	for _, action := range []string{"suspend", "revoke"} {
		if rec := moderate(t, handler, action, target.ID, moderator); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s with no outbox = %d, want 500 (%s)", action, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+target.ID.String(), owner, ""))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete with no outbox = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}

	var after models.APIToken
	if err := db.First(&after, "id = ?", target.ID).Error; err != nil {
		t.Fatalf("the token was deleted although its event could not be recorded: %v", err)
	}
	if after.Suspended || after.RevokedAt != nil {
		t.Errorf("token left suspended=%v revoked_at=%v although no event was recorded",
			after.Suspended, after.RevokedAt)
	}
}

// Events are optional. With none configured the same routes work and write
// nothing to the outbox, which nothing would ever drain.
func TestWithoutEventsNothingIsWrittenToTheOutbox(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	moderator := seedModerator(t, s, db)
	target := tokenRow(t, db, seedToken(t, s, seedUser(t, db, 5)))

	if rec := moderate(t, handler, "revoke", target.ID, moderator); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := recordedEvents(t, db); len(got) != 0 {
		t.Errorf("%d event(s) recorded with events switched off", len(got))
	}
}
