package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
)

// testHandlerWithGoogle extends testHandler with Google credentials, so a test
// can exercise a deployment that offers both providers side by side.
func testHandlerWithGoogle(t *testing.T) *Handler {
	h := testHandler(t)
	h.Cfg.GoogleClientID = "test-google-client-id"
	h.Cfg.GoogleClientSecret = "test-google-client-secret"
	return h
}

// TestProvidersOnlyMountsConfiguredCredentials pins the opt-in behaviour that
// makes Google (or any future provider) safe to add without touching an
// existing GitHub-only deployment: a provider is registered only when both its
// client ID and secret are set.
func TestProvidersOnlyMountsConfiguredCredentials(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want []string
	}{
		{
			name: "neither configured",
			cfg:  &config.Config{},
			want: nil,
		},
		{
			name: "github only, the historical default",
			cfg: &config.Config{
				GitHubClientID: "id", GitHubClientSecret: "secret",
			},
			want: []string{"github"},
		},
		{
			name: "google only",
			cfg: &config.Config{
				GoogleClientID: "id", GoogleClientSecret: "secret",
			},
			want: []string{"google"},
		},
		{
			name: "both configured",
			cfg: &config.Config{
				GitHubClientID: "id", GitHubClientSecret: "secret",
				GoogleClientID: "id", GoogleClientSecret: "secret",
			},
			want: []string{"github", "google"},
		},
		{
			name: "a client id with no secret does not count as configured",
			cfg: &config.Config{
				GitHubClientID: "id",
				GoogleClientID: "id",
			},
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{Cfg: tc.cfg}
			got := h.providers()
			if len(got) != len(tc.want) {
				t.Fatalf("providers() = %d entries, want %d (%v)", len(got), len(tc.want), tc.want)
			}
			for i, name := range tc.want {
				if got[i].Name() != name {
					t.Errorf("providers()[%d].Name() = %q, want %q", i, got[i].Name(), name)
				}
			}
		})
	}
}

// TestProvidersCarryTheirOwnBootstrapEmail guards the wiring that keeps the
// two bootstrap variables from ever being read by the wrong provider: each
// registeredProvider must carry only its own configuration's address.
func TestProvidersCarryTheirOwnBootstrapEmail(t *testing.T) {
	h := &Handler{Cfg: &config.Config{
		GitHubClientID: "id", GitHubClientSecret: "secret",
		GoogleClientID: "id", GoogleClientSecret: "secret",
		FirstSuperuserGitHubEmail: "founder@github.example",
		FirstSuperuserGoogleEmail: "founder@google.example",
	}}

	providers := h.providers()
	if len(providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(providers))
	}

	byName := map[string]registeredProvider{}
	for _, p := range providers {
		byName[p.Name()] = p
	}

	if got := byName["github"].firstSuperuserEmail; got != "founder@github.example" {
		t.Errorf("github firstSuperuserEmail = %q, want the GitHub address", got)
	}
	if got := byName["google"].firstSuperuserEmail; got != "founder@google.example" {
		t.Errorf("google firstSuperuserEmail = %q, want the Google address", got)
	}
}

// TestUnconfiguredProviderRouteIsNotMounted is the flip side of
// TestGoogleIssueRedirects: absent Google credentials, its routes must not
// exist at all, exactly as they never have on a GitHub-only deployment.
func TestUnconfiguredProviderRouteIsNotMounted(t *testing.T) {
	handler := newRouter(testHandler(t)) // GitHub only, no Google credentials

	for _, path := range []string{"/auth/google/issue", "/auth/google/callback"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, browserRequest(http.MethodGet, path))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: expected 404 for an unconfigured provider, got %d", path, rec.Code)
		}
	}
}

// TestGoogleIssueRedirects mirrors TestGitHubIssueRedirects: the same
// anonymous-token logic, driven through a second provider.
func TestGoogleIssueRedirects(t *testing.T) {
	handler := newRouter(testHandlerWithGoogle(t))

	req := browserRequest(http.MethodGet, "/auth/google/issue")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307, got %d (%s)", rec.Code, rec.Body.String())
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parsing Location: %v", err)
	}
	if loc.Host != "accounts.google.com" {
		t.Errorf("expected redirect to accounts.google.com, got %q", loc.Host)
	}

	q := loc.Query()
	if got := q.Get("client_id"); got != "test-google-client-id" {
		t.Errorf("expected client_id from config, got %q", got)
	}
	if got := q.Get("redirect_uri"); got != "http://127.0.0.1:8080/auth/google/callback" {
		t.Errorf("unexpected redirect_uri %q", got)
	}
	// Only "openid" is requested: FirstSuperuserGoogleEmail is unset in this
	// config, so the email scope must not be asked for either - the same
	// least-privilege rule GitHub's consent screen already gets.
	if scope := q.Get("scope"); scope != "openid" {
		t.Errorf("expected only the openid scope, got %q", scope)
	}

	state := q.Get("state")
	if state == "" {
		t.Fatal("expected a state parameter")
	}
	var found bool
	for _, c := range rec.Result().Cookies() {
		if c.Name != stateCookie {
			continue
		}
		found = true
		gotState, gotIntent := parseStateCookie(c.Value)
		if gotState != state {
			t.Errorf("state cookie %q does not match URL state %q", gotState, state)
		}
		if gotIntent.Name != defaultTokenName {
			t.Errorf("expected the default token name, got %q", gotIntent.Name)
		}
	}
	if !found {
		t.Fatalf("expected a %s cookie to be set", stateCookie)
	}
}

// TestGoogleCallbackRejectsBadState mirrors TestGitHubCallbackRejectsBadState:
// the CSRF guard is shared code and must hold for every mounted provider, not
// just the first one that existed.
func TestGoogleCallbackRejectsBadState(t *testing.T) {
	handler := newRouter(testHandlerWithGoogle(t))

	cases := []struct {
		name   string
		cookie *http.Cookie
		query  string
	}{
		{"no cookie", nil, "?state=abc&code=xyz"},
		{"mismatched state", &http.Cookie{Name: stateCookie, Value: "expected"}, "?state=attacker&code=xyz"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/auth/google/callback"+tc.query, nil)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", rec.Code)
			}
		})
	}
}

// TestGoogleCallbackReportsDenial checks the provider-specific wording reaches
// the response: the message must name the provider that actually refused, not
// a hardcoded "GitHub".
func TestGoogleCallbackReportsDenial(t *testing.T) {
	handler := newRouter(testHandlerWithGoogle(t))

	state := "state-value"
	req := httptest.NewRequest(http.MethodGet,
		"/auth/google/callback?state="+state+"&error=access_denied", nil)
	req.AddCookie(&http.Cookie{Name: stateCookie, Value: state})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	if got := rec.Body.String(); !strings.Contains(got, "Google authorization was denied") {
		t.Errorf("expected the Google-specific denial message, got %q", got)
	}
}

// TestBothProvidersIssueRequiresBrowserNavigation checks the shared guard
// applies to a second provider too, without repeating every sub-case
// TestIssueRequiresBrowserNavigation already covers for GitHub.
func TestBothProvidersIssueRequiresBrowserNavigation(t *testing.T) {
	handler := newRouter(testHandlerWithGoogle(t))

	for _, path := range []string{"/auth/github/issue", "/auth/google/issue"} {
		req := httptest.NewRequest(http.MethodGet, path, nil) // no fetch metadata at all
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400 without browser navigation, got %d", path, rec.Code)
		}
	}
}
