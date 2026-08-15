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
// persists — which is now the identifier and nothing else. ProviderUserID is
// the provider's own stable identifier, never a username, since usernames can
// be changed and reused.
//
// Names and email addresses are deliberately not read from the provider. The
// service authenticates accounts, not people, so anything beyond "this is the
// same account as last time" would be data it has no use for and would have to
// protect.
type Profile struct {
	ProviderUserID string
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
			// No scopes. The numeric account ID is public data on /user, so
			// authorization needs nothing further — and asking for less is
			// both the honest consent prompt and one fewer thing to leak.
			Scopes:   nil,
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

// githubUser is the subset of GitHub's /user payload that matters here, which
// is the immutable numeric ID. The response carries a login, a name, and an
// email alongside it; none are decoded, so they never enter the process.
type githubUser struct {
	ID int64 `json:"id"`
}

// fetchProfile reads the authenticated account's identifier.
func fetchProfile(ctx context.Context, client *http.Client) (*Profile, error) {
	var user githubUser
	if err := getJSON(ctx, client, "https://api.github.com/user", &user); err != nil {
		return nil, fmt.Errorf("read github profile: %w", err)
	}
	if user.ID == 0 {
		return nil, errors.New("github returned a profile without an id")
	}

	return &Profile{ProviderUserID: fmt.Sprintf("%d", user.ID)}, nil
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
