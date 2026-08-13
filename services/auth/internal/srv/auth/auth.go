// Package auth implements the external identity provider integrations and the
// session tokens issued once a provider has vouched for a user. It owns no HTTP
// routes: handlers in internal/api drive this package.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// ProviderGitHub is the value stored in models.OAuthIdentity.Provider.
const ProviderGitHub = "github"

// Profile is the provider-agnostic subset of an external account that NoGraph
// persists. ProviderUserID is the provider's own stable identifier, never a
// username, since usernames can be changed and reused.
type Profile struct {
	ProviderUserID string
	Email          string
	Name           string
}

// GitHub drives the GitHub OAuth2 authorization-code flow.
type GitHub struct {
	cfg *oauth2.Config
}

// NewGitHub builds the provider from credentials supplied by the environment.
// redirectURL must match the "Authorization callback URL" registered on the
// GitHub OAuth app exactly, including scheme and port.
func NewGitHub(clientID, clientSecret, redirectURL string) *GitHub {
	return &GitHub{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			// read:user covers the profile; user:email exposes a private
			// primary address when the account hides it.
			Scopes:   []string{"read:user", "user:email"},
			Endpoint: github.Endpoint,
		},
	}
}

// AuthCodeURL is where the browser should be sent to begin authorization.
// state is echoed back to the callback and must be verified there.
func (g *GitHub) AuthCodeURL(state string) string {
	return g.cfg.AuthCodeURL(state)
}

// Authenticate trades an authorization code for the account's profile.
func (g *GitHub) Authenticate(ctx context.Context, code string) (*Profile, error) {
	token, err := g.cfg.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("exchange authorization code: %w", err)
	}
	return fetchProfile(ctx, g.cfg.Client(ctx, token))
}

// githubUser is the subset of GitHub's /user payload that matters here.
type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// fetchProfile reads the authenticated account, falling back to the emails
// endpoint when the primary address is not public.
func fetchProfile(ctx context.Context, client *http.Client) (*Profile, error) {
	var user githubUser
	if err := getJSON(ctx, client, "https://api.github.com/user", &user); err != nil {
		return nil, fmt.Errorf("read github profile: %w", err)
	}
	if user.ID == 0 {
		return nil, errors.New("github returned a profile without an id")
	}

	email := user.Email
	if email == "" {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		// A revoked user:email scope is not fatal here; the noreply fallback
		// below keeps the login working.
		if err := getJSON(ctx, client, "https://api.github.com/user/emails", &emails); err == nil {
			for _, e := range emails {
				if e.Primary && e.Verified {
					email = e.Email
					break
				}
			}
		}
	}

	// models.User.Email is NOT NULL. GitHub's own noreply form keeps the column
	// populated without inventing an address that might route somewhere real.
	if email == "" {
		email = fmt.Sprintf("%d+%s@users.noreply.github.com", user.ID, user.Login)
	}

	name := user.Name
	if name == "" {
		name = user.Login
	}

	return &Profile{
		ProviderUserID: fmt.Sprintf("%d", user.ID),
		Email:          email,
		Name:           name,
	}, nil
}

func getJSON(ctx context.Context, client *http.Client, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: unexpected status %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}
