package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestNewGoogleScopes(t *testing.T) {
	t.Run("openid only by default", func(t *testing.T) {
		g := NewGoogle("id", "secret", "https://example.com/callback", false)
		if got := g.cfg.Scopes; len(got) != 1 || got[0] != "openid" {
			t.Errorf("expected [openid], got %v", got)
		}
	})

	t.Run("adds email only when requested", func(t *testing.T) {
		g := NewGoogle("id", "secret", "https://example.com/callback", true)
		if got := g.cfg.Scopes; len(got) != 2 || got[0] != "openid" || got[1] != "email" {
			t.Errorf("expected [openid email], got %v", got)
		}
	})
}

func TestGoogleAuthCodeURL(t *testing.T) {
	g := NewGoogle("client-456", "secret", "https://example.com/auth/google/callback", false)

	loc, err := url.Parse(g.AuthCodeURL("state-xyz"))
	if err != nil {
		t.Fatalf("parsing AuthCodeURL: %v", err)
	}
	if loc.Host != "accounts.google.com" {
		t.Errorf("expected accounts.google.com, got %q", loc.Host)
	}
	q := loc.Query()
	if got := q.Get("client_id"); got != "client-456" {
		t.Errorf("client_id = %q", got)
	}
	if got := q.Get("state"); got != "state-xyz" {
		t.Errorf("state = %q", got)
	}
	if got := q.Get("redirect_uri"); got != "https://example.com/auth/google/callback" {
		t.Errorf("redirect_uri = %q", got)
	}
	if got := q.Get("scope"); got != "openid" {
		t.Errorf("scope = %q, want %q", got, "openid")
	}
}

func TestGoogleNameAndDisplayName(t *testing.T) {
	g := NewGoogle("id", "secret", "https://example.com/callback", false)
	if g.Name() != ProviderGoogle {
		t.Errorf("Name() = %q, want %q", g.Name(), ProviderGoogle)
	}
	if g.Name() != "google" {
		t.Errorf("Name() = %q, want the literal stored in OAuthIdentity.Provider", g.Name())
	}
	if g.DisplayName() != "Google" {
		t.Errorf("DisplayName() = %q, want %q", g.DisplayName(), "Google")
	}
}

// googleTestServer serves a canned userinfo response, recording every request
// path and Accept header it saw.
func googleTestServer(t *testing.T, body string) (*httptest.Server, *[]string, *[]string) {
	t.Helper()
	var paths []string
	var accepts []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		accepts = append(accepts, r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, &paths, &accepts
}

func TestFetchGoogleProfileWithoutEmails(t *testing.T) {
	ts, _, accepts := googleTestServer(t,
		`{"sub":"109876543","email":"user@example.com","email_verified":true}`)

	profile, err := fetchGoogleProfile(t.Context(), redirectingClient(t, ts), false)
	if err != nil {
		t.Fatalf("fetchGoogleProfile: %v", err)
	}
	if profile.ProviderUserID != "109876543" {
		t.Errorf("ProviderUserID = %q, want %q", profile.ProviderUserID, "109876543")
	}
	// withEmails false: the address must not surface even though Google
	// reported it as present and verified - the scope was never requested, so
	// nothing here should assume the field is trustworthy.
	if len(profile.VerifiedEmails) != 0 {
		t.Errorf("expected no emails without the scope, got %v", profile.VerifiedEmails)
	}
	if (*accepts)[0] != "application/json" {
		t.Errorf("Accept header = %q, want application/json", (*accepts)[0])
	}
}

func TestFetchGoogleProfileWithVerifiedEmail(t *testing.T) {
	ts, _, _ := googleTestServer(t,
		`{"sub":"1","email":"verified@example.com","email_verified":true}`)

	profile, err := fetchGoogleProfile(t.Context(), redirectingClient(t, ts), true)
	if err != nil {
		t.Fatalf("fetchGoogleProfile: %v", err)
	}
	if len(profile.VerifiedEmails) != 1 || profile.VerifiedEmails[0] != "verified@example.com" {
		t.Errorf("VerifiedEmails = %v, want [verified@example.com]", profile.VerifiedEmails)
	}
}

// TestFetchGoogleProfileDropsUnverifiedEmail is the security case, mirroring
// GitHub's: anyone can put any address on an account, so an address Google
// itself has not verified must never be treated as belonging to the caller.
func TestFetchGoogleProfileDropsUnverifiedEmail(t *testing.T) {
	ts, _, _ := googleTestServer(t,
		`{"sub":"2","email":"unverified@example.com","email_verified":false}`)

	profile, err := fetchGoogleProfile(t.Context(), redirectingClient(t, ts), true)
	if err != nil {
		t.Fatalf("fetchGoogleProfile: %v", err)
	}
	if len(profile.VerifiedEmails) != 0 {
		t.Errorf("expected an unverified email to be dropped, got %v", profile.VerifiedEmails)
	}
}

func TestFetchGoogleProfileRejectsMissingSub(t *testing.T) {
	ts, _, _ := googleTestServer(t, `{"email":"user@example.com","email_verified":true}`)

	if _, err := fetchGoogleProfile(t.Context(), redirectingClient(t, ts), false); err == nil {
		t.Fatal("expected an error for a profile with no sub")
	}
}
