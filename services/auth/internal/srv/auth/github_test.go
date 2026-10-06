package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestNewGitHubScopes(t *testing.T) {
	t.Run("no scopes by default", func(t *testing.T) {
		g := NewGitHub("id", "secret", "https://example.com/callback", false)
		if got := g.cfg.Scopes; len(got) != 0 {
			t.Errorf("expected no scopes, got %v", got)
		}
	})

	t.Run("user:email only when requested", func(t *testing.T) {
		g := NewGitHub("id", "secret", "https://example.com/callback", true)
		if got := g.cfg.Scopes; len(got) != 1 || got[0] != "user:email" {
			t.Errorf("expected [user:email], got %v", got)
		}
	})
}

func TestGitHubAuthCodeURL(t *testing.T) {
	g := NewGitHub("client-123", "secret", "https://example.com/auth/github/callback", false)

	loc, err := url.Parse(g.AuthCodeURL("state-abc"))
	if err != nil {
		t.Fatalf("parsing AuthCodeURL: %v", err)
	}
	if loc.Host != "github.com" {
		t.Errorf("expected github.com, got %q", loc.Host)
	}
	q := loc.Query()
	if got := q.Get("client_id"); got != "client-123" {
		t.Errorf("client_id = %q", got)
	}
	if got := q.Get("state"); got != "state-abc" {
		t.Errorf("state = %q", got)
	}
	if got := q.Get("redirect_uri"); got != "https://example.com/auth/github/callback" {
		t.Errorf("redirect_uri = %q", got)
	}
}

func TestGitHubNameAndDisplayName(t *testing.T) {
	g := NewGitHub("id", "secret", "https://example.com/callback", false)
	if g.Name() != ProviderGitHub {
		t.Errorf("Name() = %q, want %q", g.Name(), ProviderGitHub)
	}
	if g.Name() != "github" {
		t.Errorf("Name() = %q, want the literal stored in OAuthIdentity.Provider", g.Name())
	}
	if g.DisplayName() != "GitHub" {
		t.Errorf("DisplayName() = %q, want %q", g.DisplayName(), "GitHub")
	}
}

// githubTestServer serves canned /user and /user/emails responses, recording
// every request path and Accept header it saw so a test can assert on them.
func githubTestServer(t *testing.T, userBody string, emailsBody string, emailsStatus int) (*httptest.Server, *[]string, *[]string) {
	t.Helper()
	var paths []string
	var accepts []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		accepts = append(accepts, r.Header.Get("Accept"))

		switch r.URL.Path {
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(userBody))
		case "/user/emails":
			if emailsStatus != 0 {
				w.WriteHeader(emailsStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(emailsBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &paths, &accepts
}

func TestFetchProfileWithoutEmails(t *testing.T) {
	ts, paths, accepts := githubTestServer(t, `{"id": 42}`, "", 0)

	profile, err := fetchProfile(t.Context(), redirectingClient(t, ts), false)
	if err != nil {
		t.Fatalf("fetchProfile: %v", err)
	}
	if profile.ProviderUserID != "42" {
		t.Errorf("ProviderUserID = %q, want %q", profile.ProviderUserID, "42")
	}
	if len(profile.VerifiedEmails) != 0 {
		t.Errorf("expected no emails requested, got %v", profile.VerifiedEmails)
	}
	if len(*paths) != 1 || (*paths)[0] != "/user" {
		t.Errorf("expected only /user to be called, got %v", *paths)
	}
	if (*accepts)[0] != githubAccept {
		t.Errorf("Accept header = %q, want %q", (*accepts)[0], githubAccept)
	}
}

func TestFetchProfileFiltersUnverifiedEmails(t *testing.T) {
	emails, err := json.Marshal([]githubEmail{
		{Email: "verified@example.com", Verified: true},
		{Email: "unverified@example.com", Verified: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts, _, _ := githubTestServer(t, `{"id": 7}`, string(emails), 0)

	profile, err := fetchProfile(t.Context(), redirectingClient(t, ts), true)
	if err != nil {
		t.Fatalf("fetchProfile: %v", err)
	}
	if len(profile.VerifiedEmails) != 1 || profile.VerifiedEmails[0] != "verified@example.com" {
		t.Errorf("VerifiedEmails = %v, want only the verified address", profile.VerifiedEmails)
	}
}

func TestFetchProfileEmailFailureIsNotFatal(t *testing.T) {
	ts, _, _ := githubTestServer(t, `{"id": 7}`, "", http.StatusForbidden)

	profile, err := fetchProfile(t.Context(), redirectingClient(t, ts), true)
	if err != nil {
		t.Fatalf("expected a refused email scope to still yield a profile, got error: %v", err)
	}
	if profile.ProviderUserID != "7" {
		t.Errorf("ProviderUserID = %q, want %q", profile.ProviderUserID, "7")
	}
	if len(profile.VerifiedEmails) != 0 {
		t.Errorf("expected no emails, got %v", profile.VerifiedEmails)
	}
}

func TestFetchProfileRejectsMissingID(t *testing.T) {
	ts, _, _ := githubTestServer(t, `{"id": 0}`, "", 0)

	if _, err := fetchProfile(t.Context(), redirectingClient(t, ts), false); err == nil {
		t.Fatal("expected an error for a profile with no id")
	}
}
