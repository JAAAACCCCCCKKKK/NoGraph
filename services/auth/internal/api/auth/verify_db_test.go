package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/google/uuid"
)

// verify posts a body verbatim to /auth/verify, so a test can send malformed
// JSON as easily as a valid document. No Authorization header: the route is
// public, and that is part of what these tests pin.
func verify(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/auth/verify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// verifyHash asks about a token's hash, which is what a downstream service
// would compute from the credential it was handed.
func verifyHash(t *testing.T, handler http.Handler, plaintext string) *httptest.ResponseRecorder {
	t.Helper()
	return verify(t, handler, `{"hash":"`+srvauth.HashToken(plaintext)+`"}`)
}

// permissionStrings pulls the permissions array out of a verify response.
func permissionStrings(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()

	raw, ok := decodeJSON(t, rec)["permissions"].([]any)
	if !ok {
		t.Fatalf("permissions is not an array: %s", rec.Body.String())
	}
	names := make([]string, 0, len(raw))
	for _, entry := range raw {
		name, _ := entry.(string)
		names = append(names, name)
	}
	return names
}

// TestVerifyResolvesALiveToken is the happy path, and pins which ID comes
// back: the token's, not its owner's. A downstream service keys its records on
// this, and authorization here hangs off the token, so returning the user ID
// would silently merge two actors with different powers into one.
func TestVerifyResolvesALiveToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	record := tokenRow(t, db, token)

	rec := verifyHash(t, handler, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	body := decodeJSON(t, rec)
	if body["id"] != record.ID.String() {
		t.Errorf("id = %v, want the token id %s", body["id"], record.ID)
	}
	if body["id"] == user.ID.String() {
		t.Error("verify returned the user id; it must return the token id")
	}
	if body["usable"] != true {
		t.Errorf("usable = %v, want true", body["usable"])
	}
	if got := permissionStrings(t, rec); len(got) != 1 || got[0] != models.PermTokensRevoke {
		t.Errorf("permissions = %v, want [%s]", got, models.PermTokensRevoke)
	}
}

// TestVerifyDistinguishesTwoTokensOfOneUser is the reason the token ID is the
// actor: same person, different powers, and verify must not blur them.
func TestVerifyDistinguishesTwoTokensOfOneUser(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	powerful := seedToken(t, s, user, models.PermTokensRevoke)
	plain := seedToken(t, s, user)

	powerfulBody := decodeJSON(t, verifyHash(t, handler, powerful))
	plainRec := verifyHash(t, handler, plain)
	plainBody := decodeJSON(t, plainRec)

	if powerfulBody["id"] == plainBody["id"] {
		t.Fatal("two tokens of one user resolved to the same actor id")
	}
	if got := permissionStrings(t, plainRec); len(got) != 0 {
		t.Errorf("the plain token should carry no permissions, got %v", got)
	}
}

// TestVerifyReturnsAnEmptyArrayNotNull: an ordinary token has no permissions,
// and a caller iterating the field must not have to guard against null.
func TestVerifyReturnsAnEmptyArrayNotNull(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))

	rec := verifyHash(t, handler, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"permissions":[]`) {
		t.Errorf("expected permissions to serialize as [], got %s", rec.Body.String())
	}
}

// TestVerifyRejectsAnUnknownHashWith401: nothing has this hash, so there is
// nothing to talk about. This is the one place the API distinguishes "absent"
// from "refused", because the caller is asking about somebody else's
// credential rather than presenting its own.
func TestVerifyRejectsAnUnknownHashWith401(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)

	unknown, err := srvauth.NewPAT()
	if err != nil {
		t.Fatalf("minting an unrelated token: %v", err)
	}

	rec := verifyHash(t, handler, unknown.Plaintext)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an unknown hash, got %d (%s)", rec.Code, rec.Body.String())
	}
	// A hash that names nothing must not be answered with an actor.
	if _, present := decodeJSON(t, rec)["id"]; present {
		t.Error("the 401 body carries an actor id")
	}
}

// TestVerifyRefusesAModeratedTokenWith403 covers both kinds of hold, and that
// the refusal still names the actor.
//
// The body is what makes the usable field worth having: a service refusing a
// request has a legitimate use for the identity it is refusing — a log line,
// an audit trail, a message telling its user which access is on hold.
func TestVerifyRefusesAModeratedTokenWith403(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	moderatorToken := seedModerator(t, s, db)

	t.Run("suspended", func(t *testing.T) {
		user := seedMinter(t, db, models.PermTokensRevoke)
		token := seedToken(t, s, user, models.PermTokensRevoke)
		record := tokenRow(t, db, token)

		if rec := moderate(t, handler, "suspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
		}

		rec := verifyHash(t, handler, token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for a suspended token, got %d (%s)", rec.Code, rec.Body.String())
		}
		body := decodeJSON(t, rec)
		if body["id"] != record.ID.String() {
			t.Errorf("the 403 must still name the actor, got id = %v", body["id"])
		}
		if body["usable"] != false {
			t.Errorf("usable = %v, want false", body["usable"])
		}
		// The permissions it holds but may not exercise are still reported,
		// which is what lets a caller explain the refusal.
		if got := permissionStrings(t, rec); len(got) != 1 || got[0] != models.PermTokensRevoke {
			t.Errorf("permissions = %v, want them reported on a 403 too", got)
		}
	})

	t.Run("revoked", func(t *testing.T) {
		user := seedUser(t, db, 5)
		token := seedToken(t, s, user)
		record := tokenRow(t, db, token)

		if rec := moderate(t, handler, "revoke", record.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from revoke, got %d (%s)", rec.Code, rec.Body.String())
		}

		rec := verifyHash(t, handler, token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for a revoked token, got %d (%s)", rec.Code, rec.Body.String())
		}
		if decodeJSON(t, rec)["usable"] != false {
			t.Error("a revoked token reported as usable")
		}
	})
}

// TestVerifyFollowsASuspensionRoundTrip: the answer tracks the database, in
// both directions, with no caching in the way.
func TestVerifyFollowsASuspensionRoundTrip(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	record := tokenRow(t, db, token)
	moderatorToken := seedModerator(t, s, db)

	// Prime the auth cache, so a stale entry would have a chance to be wrong.
	if code := statusOf(t, handler, token); code != http.StatusOK {
		t.Fatalf("expected 200 priming the cache, got %d", code)
	}

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 before suspension, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := moderate(t, handler, "suspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 while suspended, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := moderate(t, handler, "unsuspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from unsuspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after unsuspending, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyTellsADeletedTokenFromAHeldOne is the distinction the endpoint
// exists to draw, and the reason it reads the database rather than the auth
// cache: a cache tombstone records only that a hash stopped being valid, not
// whether it was moderated or never existed at all.
func TestVerifyTellsADeletedTokenFromAHeldOne(t *testing.T) {
	s, db := dbServerWithRedis(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	deleted := seedToken(t, s, user)
	held := seedToken(t, s, user)
	deletedRow := tokenRow(t, db, deleted)
	heldRow := tokenRow(t, db, held)
	moderatorToken := seedModerator(t, s, db)

	// Both are cached as live first, so both leave a tombstone behind.
	for _, token := range []string{deleted, held} {
		if code := statusOf(t, handler, token); code != http.StatusOK {
			t.Fatalf("expected 200 priming the cache, got %d", code)
		}
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedRequest(http.MethodDelete, "/auth/tokens/"+deletedRow.ID.String(), held, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from delete, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := moderate(t, handler, "suspend", heldRow.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}

	if rec := verifyHash(t, handler, deleted); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a deleted token must be 401, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := verifyHash(t, handler, held); rec.Code != http.StatusForbidden {
		t.Fatalf("a suspended token must be 403, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyRejectsMalformedRequests: everything here is answered before a
// query runs, so a malformed guess never costs a lookup.
func TestVerifyRejectsMalformedRequests(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)

	cases := []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"malformed json", `{"hash":`},
		{"not an object", `"abc"`},
		{"wrong type", `{"hash":42}`},
		{"field absent", `{}`},
		{"empty hash", `{"hash":""}`},
		{"whitespace only", `{"hash":"   "}`},
		{"one char short", `{"hash":"` + strings.Repeat("a", 63) + `"}`},
		{"one char long", `{"hash":"` + strings.Repeat("a", 65) + `"}`},
		{"non-hex characters", `{"hash":"` + strings.Repeat("z", 64) + `"}`},
		{"right length, wrong alphabet", `{"hash":"` + strings.Repeat("g", 64) + `"}`},
		{"a plaintext token, not its hash", `{"hash":"ngp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := verify(t, handler, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestVerifyAcceptsEitherCasing: HashToken emits lowercase, but a hash that
// picked up upper case somewhere in transit is still a well-formed question
// and must not come back as a misleading 401.
func TestVerifyAcceptsEitherCasing(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))
	record := tokenRow(t, db, token)
	upper := strings.ToUpper(srvauth.HashToken(token))

	rec := verify(t, handler, `{"hash":"`+upper+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for an upper-cased hash, got %d (%s)", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["id"] != record.ID.String() {
		t.Error("an upper-cased hash resolved to the wrong actor")
	}

	// Surrounding whitespace is trimmed too.
	padded := verify(t, handler, `{"hash":"  `+srvauth.HashToken(token)+`  "}`)
	if padded.Code != http.StatusOK {
		t.Fatalf("expected 200 for a padded hash, got %d (%s)", padded.Code, padded.Body.String())
	}
}

// TestVerifyNeedsNoCredential is the integration premise: a downstream service
// holds its user's hash, not a token of its own. Requiring one would mean
// every such service had to be provisioned before it could check anybody.
func TestVerifyNeedsNoCredential(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))

	// No Authorization header at all — verify() never sets one.
	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 without a credential, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestVerifyNeverEchoesTheSecret: the endpoint is handed a digest and must not
// return anything that resembles a credential, in any branch.
func TestVerifyNeverEchoesTheSecret(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedUser(t, db, 5)
	token := seedToken(t, s, user)
	record := tokenRow(t, db, token)
	hash := srvauth.HashToken(token)
	moderatorToken := seedModerator(t, s, db)

	check := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		body := rec.Body.String()
		if strings.Contains(body, token) {
			t.Error("the response leaks the token plaintext")
		}
		if strings.Contains(body, hash) {
			t.Error("the response echoes the token hash")
		}
		if strings.Contains(body, user.ID.String()) {
			t.Error("the response leaks the owning user's id")
		}
	}

	t.Run("on 200", func(t *testing.T) { check(t, verifyHash(t, handler, token)) })

	if rec := moderate(t, handler, "suspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
	}
	t.Run("on 403", func(t *testing.T) { check(t, verifyHash(t, handler, token)) })
}

// TestVerifyIgnoresAnyIdentityTheCallerAsserts: the hash is the whole
// question. Nothing else in the body is read, so a caller cannot name an actor
// it likes and be believed.
func TestVerifyIgnoresAnyIdentityTheCallerAsserts(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))
	record := tokenRow(t, db, token)
	other := uuid.New()

	rec := verify(t, handler, `{"hash":"`+srvauth.HashToken(token)+`","id":"`+other.String()+
		`","usable":false,"permissions":["tokens.revoke"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	body := decodeJSON(t, rec)
	if body["id"] != record.ID.String() {
		t.Errorf("the caller's asserted id was believed: got %v", body["id"])
	}
	if body["usable"] != true {
		t.Error("the caller's asserted usability was believed")
	}
	if got := permissionStrings(t, rec); len(got) != 0 {
		t.Errorf("the caller's asserted permissions were believed: %v", got)
	}
}

// TestVerifyRecordsLastUse: a downstream service resolving a token is that
// token being used. Without this, a credential reaching the world only through
// /auth/verify would read as untouched forever — which is exactly the signal
// someone consults before deciding a token is dormant and can go.
//
// The write is buffered rather than issued inline (see authz.Toucher), so each
// assertion drains the batch first. That is the whole visible difference: what
// lands in the column is unchanged.
func TestVerifyRecordsLastUse(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))

	if before := tokenRow(t, db, token); before.LastUsedAt != nil {
		t.Fatal("expected last_used_at to start null")
	}

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	flushTouches(t, s)

	first := tokenRow(t, db, token)
	if first.LastUsedAt == nil {
		t.Fatal("verify did not record last use")
	}

	time.Sleep(5 * time.Millisecond)

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on the second verify, got %d (%s)", rec.Code, rec.Body.String())
	}
	flushTouches(t, s)

	if second := tokenRow(t, db, token); second.LastUsedAt == nil || !second.LastUsedAt.After(*first.LastUsedAt) {
		t.Error("expected last_used_at to advance on a second verify")
	}
}

// TestVerifyDoesNotWriteOnTheRequestPath is the point of buffering: this is
// the endpoint every service in the platform calls once per inbound request,
// so a synchronous UPDATE here would put a database write on the critical path
// of the whole platform and spend most of what the answer cache saves.
//
// Asserting on the absence of a write is what makes this checkable at all: if
// the handler ever goes back to writing inline, the column is populated before
// anything asked for it to be.
func TestVerifyDoesNotWriteOnTheRequestPath(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if row := tokenRow(t, db, token); row.LastUsedAt != nil {
		t.Error("verify wrote last_used_at inline; it is meant to be buffered")
	}

	flushTouches(t, s)
	if row := tokenRow(t, db, token); row.LastUsedAt == nil {
		t.Error("the buffered write never landed")
	}
}

// TestVerifyCoalescesRepeatedUseOfOneToken: a token resolved hundreds of times
// a second is one row, and does not need hundreds of UPDATEs to say so. The
// batch collapses repeated touches of a hash into one entry, which is what
// keeps the write cost proportional to *tokens in use* rather than to request
// volume.
func TestVerifyCoalescesRepeatedUseOfOneToken(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	token := seedToken(t, s, seedUser(t, db, 5))

	for i := range 50 {
		if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
			t.Fatalf("verify %d: expected 200, got %d (%s)", i, rec.Code, rec.Body.String())
		}
	}

	if pending := s.Toucher.Pending(); pending != 1 {
		t.Errorf("50 verifies of one token left %d pending writes, want 1", pending)
	}

	flushTouches(t, s)
	if row := tokenRow(t, db, token); row.LastUsedAt == nil {
		t.Error("coalescing lost the write entirely")
	}
}

// TestVerifyRecordsUseWithoutDisturbingAnythingElse: the write is one column,
// keyed on the hash. Nothing else about the row may move with it.
func TestVerifyRecordsUseWithoutDisturbingAnythingElse(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	user := seedMinter(t, db, models.PermTokensRevoke)
	token := seedToken(t, s, user, models.PermTokensRevoke)
	before := tokenRow(t, db, token)

	if rec := verifyHash(t, handler, token); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	flushTouches(t, s)

	after := tokenRow(t, db, token)
	if after.ID != before.ID || after.UserID != before.UserID || after.Name != before.Name {
		t.Error("verify's bookkeeping write disturbed the row's identity")
	}
	if after.TokenHash != before.TokenHash {
		t.Error("verify's bookkeeping write changed the token hash")
	}
	if !after.CreatedAt.Equal(before.CreatedAt) {
		t.Error("verify's bookkeeping write changed created_at")
	}
	if after.Suspended != before.Suspended || (after.RevokedAt == nil) != (before.RevokedAt == nil) {
		t.Error("verify's bookkeeping write changed the moderation flags")
	}
}

// TestVerifyRecordsNoUseWhenItRefuses is the half that keeps an
// unauthenticated endpoint from being a write amplifier, and keeps the field
// honest.
//
// A caller holding no valid hash is answered before any write happens, so
// hammering /auth/verify with guesses costs nothing. A refused token was not
// used, either — matching RequireAuth, which touches only after a request has
// actually authenticated.
func TestVerifyRecordsNoUseWhenItRefuses(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	t.Run("malformed and unknown hashes touch nothing", func(t *testing.T) {
		token := seedToken(t, s, seedUser(t, db, 5))

		unknown, err := srvauth.NewPAT()
		if err != nil {
			t.Fatalf("minting an unrelated token: %v", err)
		}
		for _, body := range []string{
			`{"hash":"not-a-hash"}`,
			`{}`,
			`{"hash":"` + srvauth.HashToken(unknown.Plaintext) + `"}`,
		} {
			if rec := verify(t, handler, body); rec.Code == http.StatusOK {
				t.Fatalf("expected a refusal for %s, got 200", body)
			}
		}

		flushTouches(t, s)
		if row := tokenRow(t, db, token); row.LastUsedAt != nil {
			t.Error("a rejected verify touched an unrelated token")
		}
	})

	t.Run("a moderated token is not recorded as used", func(t *testing.T) {
		token := seedToken(t, s, seedUser(t, db, 5))
		record := tokenRow(t, db, token)
		moderatorToken := seedModerator(t, s, db)

		if rec := moderate(t, handler, "suspend", record.ID, moderatorToken); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from suspend, got %d (%s)", rec.Code, rec.Body.String())
		}
		if rec := verifyHash(t, handler, token); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%s)", rec.Code, rec.Body.String())
		}

		flushTouches(t, s)
		if row := tokenRow(t, db, token); row.LastUsedAt != nil {
			t.Error("a refused token was recorded as used")
		}
	})
}
