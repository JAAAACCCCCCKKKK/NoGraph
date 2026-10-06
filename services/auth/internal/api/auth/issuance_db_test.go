package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
)

// fakeProvider stands in for GitHub or Google. The handlers treat a provider
// as an interface and nothing more, so the whole issuance flow - the only
// place a token is ever created - can be driven end to end without one.
type fakeProvider struct {
	profile *srvauth.Profile
	err     error
	// codes records every authorization code the handler presented.
	codes []string
}

func (p *fakeProvider) Name() string        { return srvauth.ProviderGitHub }
func (p *fakeProvider) DisplayName() string { return "GitHub" }
func (p *fakeProvider) AuthCodeURL(state string) string {
	return "https://provider.example/consent?state=" + url.QueryEscape(state)
}
func (p *fakeProvider) Authenticate(_ context.Context, code string) (*srvauth.Profile, error) {
	p.codes = append(p.codes, code)
	return p.profile, p.err
}

// person returns a provider that authenticates as one particular account.
func person(providerUserID string, verifiedEmails ...string) *fakeProvider {
	return &fakeProvider{profile: &srvauth.Profile{ProviderUserID: providerUserID, VerifiedEmails: verifiedEmails}}
}

// beginIssue calls /issue as a browser would and returns the state the
// provider would echo back and the cookie the browser would hold.
func beginIssue(t *testing.T, h *Handler, p registeredProvider, query string) (state string, cookie *http.Cookie) {
	t.Helper()

	rec := httptest.NewRecorder()
	h.handleIssue(p).ServeHTTP(rec, browserRequest(http.MethodGet, "/auth/github/issue"+query))
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("/issue = %d (%s), want a 307 to the provider", rec.Code, rec.Body.String())
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Host != "provider.example" {
		t.Fatalf("/issue redirected to %q, want the provider", rec.Header().Get("Location"))
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("/issue set no state cookie")
	}
	return loc.Query().Get("state"), cookie
}

// finishIssue calls /callback as the provider's redirect would.
func finishIssue(h *Handler, p registeredProvider, cookie *http.Cookie, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/auth/github/callback?"+query, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.handleCallback(p).ServeHTTP(rec, req)
	return rec
}

// roundTrip runs the whole flow for one provider account and returns the
// callback's response.
func roundTrip(t *testing.T, h *Handler, p registeredProvider, query string) *httptest.ResponseRecorder {
	t.Helper()
	state, cookie := beginIssue(t, h, p, query)
	return finishIssue(h, p, cookie, "code=auth-code&state="+url.QueryEscape(state))
}

func decodeToken(t *testing.T, rec *httptest.ResponseRecorder) tokenResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("callback = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var out tokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decoding token response: %v", err)
	}
	return out
}

// me calls GET /auth/me through the real router with a token.
func me(t *testing.T, h *Handler, token string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	newRouter(h).ServeHTTP(rec, authedRequest(http.MethodGet, "/auth/me", token, ""))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestIssuanceEndToEnd is the service's reason for existing, start to finish:
// a browser asks, the provider vouches, one token comes back, and it works.
func TestIssuanceEndToEnd(t *testing.T) {
	h, db := dbServer(t)
	provider := person("1001")
	p := registeredProvider{Provider: provider}

	first := decodeToken(t, roundTrip(t, h, p, "?name=laptop"))

	if !strings.HasPrefix(first.Token, srvauth.TokenPrefix) || first.TokenType != "Bearer" {
		t.Errorf("token = %q (%s)", first.Token, first.TokenType)
	}
	if !strings.HasPrefix(first.Token, first.Prefix) {
		t.Errorf("prefix %q is not the start of the token", first.Prefix)
	}
	if len(first.Permissions) != 0 {
		t.Errorf("an ordinary account's token carries %v, want no permissions", first.Permissions)
	}
	// The account was created by this request, so this is the one response
	// that ever carries its recovery codes.
	if len(first.RecoveryCodes) != 10 {
		t.Errorf("a new account got %d recovery codes, want 10", len(first.RecoveryCodes))
	}
	if len(provider.codes) != 1 || provider.codes[0] != "auth-code" {
		t.Errorf("the provider was asked about %v, want the code from the callback", provider.codes)
	}

	// Only the hash is stored, under the name that was asked for.
	var row models.APIToken
	if err := db.Where("token_hash = ?", srvauth.HashToken(first.Token)).First(&row).Error; err != nil {
		t.Fatalf("the issued token is not in the database by its hash: %v", err)
	}
	if row.Name != "laptop" {
		t.Errorf("token name = %q, want the ?name= that was asked for", row.Name)
	}

	// And it authenticates.
	code, account := me(t, h, first.Token)
	if code != http.StatusOK || account["tokens_used"] != float64(1) {
		t.Fatalf("GET /auth/me = %d %v", code, account)
	}

	// The same person coming back gets a second token on the same account,
	// and is not shown recovery codes again - they are shown exactly once.
	second := decodeToken(t, roundTrip(t, h, p, ""))
	if second.Token == first.Token {
		t.Error("two issuances returned the same token")
	}
	if len(second.RecoveryCodes) != 0 {
		t.Errorf("a returning account was shown %d recovery codes again", len(second.RecoveryCodes))
	}
	_, again := me(t, h, second.Token)
	if again["id"] != account["id"] || again["tokens_used"] != float64(2) {
		t.Errorf("second token: account %v with %v tokens, want the same account with 2", again["id"], again["tokens_used"])
	}

	// A different provider account is a different NoGraph account.
	other := decodeToken(t, roundTrip(t, h, registeredProvider{Provider: person("1002")}, ""))
	if _, stranger := me(t, h, other.Token); stranger["id"] == account["id"] {
		t.Error("two different provider accounts resolved to one account")
	}
}

// Every refusal in the callback, and that none of them leaves the state
// cookie behind: it is single-use whatever the outcome.
func TestCallbackRefusals(t *testing.T) {
	h, db := dbServer(t)

	cases := []struct {
		name     string
		provider *fakeProvider
		// query builds the callback's query string from the real state.
		query      func(state string) string
		dropCookie bool
		wantCode   int
		wantError  string
	}{
		{"no state cookie", person("1"),
			func(s string) string { return "code=c&state=" + s }, true,
			http.StatusBadRequest, "expired"},
		{"state does not match", person("1"),
			func(string) string { return "code=c&state=forged" }, false,
			http.StatusBadRequest, "invalid OAuth state"},
		{"state missing", person("1"),
			func(string) string { return "code=c" }, false,
			http.StatusBadRequest, "invalid OAuth state"},
		{"consent declined", person("1"),
			func(s string) string { return "error=access_denied&state=" + s }, false,
			http.StatusBadRequest, "GitHub authorization was denied"},
		{"no authorization code", person("1"),
			func(s string) string { return "state=" + s }, false,
			http.StatusBadRequest, "missing authorization code"},
		{"provider unreachable", &fakeProvider{err: errors.New("dial tcp: lookup api.github.com: no such host")},
			func(s string) string { return "code=c&state=" + s }, false,
			http.StatusBadGateway, "could not reach GitHub"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := registeredProvider{Provider: tc.provider}
			state, cookie := beginIssue(t, h, p, "")
			if tc.dropCookie {
				cookie = nil
			}

			rec := finishIssue(h, p, cookie, tc.query(url.QueryEscape(state)))
			if rec.Code != tc.wantCode || !strings.Contains(rec.Body.String(), tc.wantError) {
				t.Fatalf("callback = %d %s, want %d mentioning %q", rec.Code, rec.Body.String(), tc.wantCode, tc.wantError)
			}
			// A provider's own error names hosts; none of it reaches the caller.
			if strings.Contains(rec.Body.String(), "no such host") {
				t.Errorf("the response leaks the provider error: %s", rec.Body.String())
			}

			cleared := false
			for _, c := range rec.Result().Cookies() {
				if c.Name == stateCookie && c.MaxAge < 0 {
					cleared = true
				}
			}
			if !cleared {
				t.Error("the state cookie was not cleared; it must be single-use whatever the outcome")
			}
		})
	}

	// None of those attempts created anything.
	var users, tokens int64
	db.Model(&models.User{}).Count(&users)
	db.Model(&models.APIToken{}).Count(&tokens)
	if users != 0 || tokens != 0 {
		t.Errorf("refused callbacks left %d users and %d tokens behind", users, tokens)
	}
}

// The quota is enforced at the one place tokens are minted, and says so
// plainly: it is the user's own doing and they can fix it.
func TestIssuanceStopsAtTheQuota(t *testing.T) {
	h, _ := dbServer(t)
	p := registeredProvider{Provider: person("2001")}

	var last tokenResponse
	for range 5 { // the default max_tokens
		last = decodeToken(t, roundTrip(t, h, p, ""))
	}

	rec := roundTrip(t, h, p, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "token quota reached") {
		t.Fatalf("a sixth issuance = %d %s, want 403 naming the quota", rec.Code, rec.Body.String())
	}
	if _, account := me(t, h, last.Token); account["tokens_used"] != float64(5) {
		t.Errorf("tokens_used = %v after a refused issuance, want 5", account["tokens_used"])
	}
}

// ?permissions= is a request. What comes back is its intersection with the
// account's ceiling, and anything above the ceiling is dropped, not refused.
func TestRequestedPermissionsAreCappedAtTheCeiling(t *testing.T) {
	h, db := dbServer(t)
	p := registeredProvider{Provider: person("3001")}

	// The account does not exist yet, so it has no ceiling at all.
	first := decodeToken(t, roundTrip(t, h, p, "?permissions=tokens.revoke,forum.moderate"))
	if len(first.Permissions) != 0 {
		t.Fatalf("a brand new account was granted %v", first.Permissions)
	}

	// An administrator raises the ceiling - in the database, the only place
	// that can happen.
	var identity models.OAuthIdentity
	if err := db.Where("provider_user_id = ?", "3001").First(&identity).Error; err != nil {
		t.Fatalf("finding the account: %v", err)
	}
	grantToAccount(t, db, &models.User{ID: identity.UserID}, models.PermForumModerate)

	// Existing tokens are not upgraded; a new one gets exactly what is both
	// requested and allowed.
	second := decodeToken(t, roundTrip(t, h, p, "?permissions=tokens.revoke,forum.moderate,made.up"))
	if len(second.Permissions) != 1 || second.Permissions[0] != models.PermForumModerate {
		t.Errorf("granted %v, want only %s", second.Permissions, models.PermForumModerate)
	}
	if _, account := me(t, h, first.Token); len(account["token_permissions"].([]any)) != 0 {
		t.Errorf("the earlier token was upgraded to %v", account["token_permissions"])
	}
	// Not asking is not getting, even with the ceiling raised.
	third := decodeToken(t, roundTrip(t, h, p, ""))
	if len(third.Permissions) != 0 {
		t.Errorf("a token that asked for nothing was granted %v", third.Permissions)
	}
}

// The first superuser's first token carries the whole catalogue without
// having to ask: the account was created by that same request, so there was
// no earlier chance to pass ?permissions=.
func TestBootstrapTokenCarriesTheWholeCatalogue(t *testing.T) {
	h, db := dbServer(t)
	var catalogue int64
	db.Model(&models.Permission{}).Count(&catalogue)

	founder := registeredProvider{Provider: person("4001", bootstrapEmail), firstSuperuserEmail: bootstrapEmail}
	token := decodeToken(t, roundTrip(t, h, founder, ""))
	if int64(len(token.Permissions)) != catalogue {
		t.Errorf("the bootstrap token carries %v, want all %d permissions", token.Permissions, catalogue)
	}

	// Someone else, afterwards, with the same address configured but not
	// theirs, gets nothing.
	stranger := registeredProvider{Provider: person("4002", "someone@else.example"), firstSuperuserEmail: bootstrapEmail}
	if got := decodeToken(t, roundTrip(t, h, stranger, "?permissions=tokens.revoke")); len(got.Permissions) != 0 {
		t.Errorf("an account without the bootstrap address was granted %v", got.Permissions)
	}
}

// With SPA_REDIRECT_URL set the callback hands the browser a single-use code
// instead of the token, because a redirect can only carry a secret in a URL.
func TestSPAFlowHandsOffInsteadOfReturningTheToken(t *testing.T) {
	h, _ := dbServer(t)
	h.Cfg.SPARedirectURL = "https://app.example.com/signed-in"
	p := registeredProvider{Provider: person("5001")}

	rec := roundTrip(t, h, p, "?name=browser")
	if rec.Code != http.StatusFound {
		t.Fatalf("callback = %d (%s), want a 302 to the app", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Host != "app.example.com" || loc.Path != "/signed-in" {
		t.Fatalf("redirected to %q, want the configured app", rec.Header().Get("Location"))
	}
	handoff := loc.Query().Get("handoff")
	if !strings.HasPrefix(handoff, srvauth.HandoffPrefix) {
		t.Fatalf("handoff = %q, want a handoff code", handoff)
	}
	// The token itself is nowhere in the redirect.
	if strings.Contains(rec.Header().Get("Location"), srvauth.TokenPrefix) || strings.Contains(rec.Body.String(), srvauth.TokenPrefix) {
		t.Error("the redirect carries a token; only the handoff code may travel in a URL")
	}

	exchange := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/exchange", strings.NewReader(`{"handoff":"`+handoff+`"}`))
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		newRouter(h).ServeHTTP(out, req)
		return out
	}

	token := decodeToken(t, exchange())
	if len(token.RecoveryCodes) != 10 {
		t.Errorf("the exchange delivered %d recovery codes for a new account, want 10", len(token.RecoveryCodes))
	}
	if code, _ := me(t, h, token.Token); code != http.StatusOK {
		t.Errorf("the exchanged token does not authenticate: %d", code)
	}
	if again := exchange(); again.Code == http.StatusOK {
		t.Error("the handoff code worked twice")
	}
}

// In the SPA flow an exhausted quota is reported at the callback, before the
// browser is bounced into the app to fail there.
func TestSPAFlowReportsAnExhaustedQuotaAtTheCallback(t *testing.T) {
	h, db := dbServer(t)
	p := registeredProvider{Provider: person("6001")}
	for range 5 {
		decodeToken(t, roundTrip(t, h, p, ""))
	}

	h.Cfg.SPARedirectURL = "https://app.example.com/signed-in"
	rec := roundTrip(t, h, p, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "token quota reached") {
		t.Fatalf("callback = %d %s, want 403 naming the quota", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Location") != "" {
		t.Error("an exhausted account was still redirected into the app")
	}
	var handoffs int64
	db.Model(&models.AuthHandoff{}).Count(&handoffs)
	if handoffs != 0 {
		t.Errorf("%d handoff codes were minted for an account that cannot use them", handoffs)
	}
}

// A state cookie that has been tampered with or truncated degrades to the
// default token name. It never fails issuance, and never grants anything:
// the state comparison is the control, and that part still has to match.
func TestDamagedStateCookieFallsBackToDefaults(t *testing.T) {
	for name, value := range map[string]string{
		"no intent at all":    "state-only",
		"intent not base64":   "abc|!!!not-base64!!!",
		"intent not json":     "abc|bm90IGpzb24",
		"intent with no name": "abc|e30", // {}
	} {
		t.Run(name, func(t *testing.T) {
			_, intent := parseStateCookie(value)
			if intent.Name != defaultTokenName || len(intent.Permissions) != 0 {
				t.Errorf("intent = %+v, want the default name and no permissions", intent)
			}
		})
	}
}

func TestIssueRejectsAnOverlongName(t *testing.T) {
	h := testHandler(t)
	rec := httptest.NewRecorder()
	h.handleIssue(registeredProvider{Provider: person("1")}).
		ServeHTTP(rec, browserRequest(http.MethodGet, "/auth/github/issue?name="+strings.Repeat("n", maxTokenNameLen+1)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if rec.Header().Get("Location") != "" || len(rec.Result().Cookies()) != 0 {
		t.Error("a refused /issue still redirected or set a cookie")
	}
}
