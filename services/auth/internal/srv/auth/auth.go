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
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// ProviderGitHub is the value stored in models.OAuthIdentity.Provider.
const ProviderGitHub = "github"

// Profile is the provider-agnostic subset of an external account that NoGraph-Auth
// reads. ProviderUserID is the provider's own stable identifier, never a
// username, since usernames can be changed and reused. It is the only field
// that is ever persisted.
//
// Names are deliberately never read. The service authenticates accounts, not
// people, so anything beyond "this is the same account as last time" would be
// data it has no use for and would have to protect.
type Profile struct {
	ProviderUserID string

	// VerifiedEmails is populated only when the caller asked for emails, and
	// holds only addresses GitHub reports as verified. It exists for one
	// purpose — recognising the configured bootstrap superuser — and is never
	// written to the database. Nothing downstream may persist it.
	//
	// Unverified addresses are dropped rather than returned. Anyone can add any
	// address to a GitHub account; only control of the mailbox verifies it, so
	// verification is the whole reason matching on an address is safe at all.
	VerifiedEmails []string
}

// HasVerifiedEmail reports whether the account holds a given address, verified,
// comparing case-insensitively as mail systems do in practice.
func (p *Profile) HasVerifiedEmail(address string) bool {
	address = strings.TrimSpace(address)
	if address == "" {
		return false
	}
	for _, candidate := range p.VerifiedEmails {
		if strings.EqualFold(candidate, address) {
			return true
		}
	}
	return false
}

// Provider is what a supported OAuth identity source implements. Each
// implementation drives one provider's own authorization-code flow and hands
// back only the provider-agnostic Profile above - nothing provider-specific
// (a username, an access token, a raw provider payload) ever crosses this
// boundary into the rest of the service.
//
// Adding a provider means adding an implementation of this interface and
// nothing else here: internal/api/auth mounts routes and drives the flow
// purely against this shape.
type Provider interface {
	// Name is the value stored in models.OAuthIdentity.Provider and the path
	// segment /auth/{name}/issue and /auth/{name}/callback are mounted under.
	// It is written to the database, so once a provider ships this must never
	// change - doing so would orphan every identity row already stored under
	// the old name.
	Name() string

	// DisplayName is the human-readable form used in messages a caller sees,
	// e.g. "GitHub authorization was denied".
	DisplayName() string

	// AuthCodeURL is where the browser should be sent to begin authorization.
	// state is echoed back to the callback and must be verified there.
	AuthCodeURL(state string) string

	// Authenticate trades an authorization code for the account's profile.
	Authenticate(ctx context.Context, code string) (*Profile, error)
}

// GitHub drives the GitHub OAuth2 authorization-code flow.
type GitHub struct {
	cfg *oauth2.Config

	// withEmails makes Authenticate fetch verified addresses. It is off unless
	// something actually needs them, so the ordinary consent prompt asks for
	// nothing and the ordinary issuance makes one fewer API call.
	withEmails bool
}

// NewGitHub builds the provider from credentials supplied by the environment.
// redirectURL must match the "Authorization callback URL" registered on the
// GitHub OAuth app exactly, including scheme and port.
//
// withEmails adds the user:email scope. Pass it only while the bootstrap
// superuser is configured: it widens what the consent screen asks for, and the
// addresses it returns must never leave the process.
func NewGitHub(clientID, clientSecret, redirectURL string, withEmails bool) *GitHub {
	// No scopes by default. The numeric account ID is public data on /user, so
	// authorization needs nothing further — and asking for less is both the
	// honest consent prompt and one fewer thing to leak.
	var scopes []string
	if withEmails {
		scopes = []string{"user:email"}
	}

	return &GitHub{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Scopes:       scopes,
			Endpoint:     github.Endpoint,
		},
		withEmails: withEmails,
	}
}

// Name is the value stored in models.OAuthIdentity.Provider and the path
// segment this provider is mounted under.
func (g *GitHub) Name() string { return ProviderGitHub }

// DisplayName is the human-readable form used in messages a caller sees.
func (g *GitHub) DisplayName() string { return "GitHub" }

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
	return fetchProfile(ctx, g.cfg.Client(ctx, token), g.withEmails)
}

var _ Provider = (*GitHub)(nil)

// githubUser is the subset of GitHub's /user payload that matters here, which
// is the immutable numeric ID. The response carries a login, a name, and an
// email alongside it; none are decoded, so they never enter the process.
type githubUser struct {
	ID int64 `json:"id"`
}

// githubEmail is one row of /user/emails.
type githubEmail struct {
	Email    string `json:"email"`
	Verified bool   `json:"verified"`
}

// fetchProfile reads the authenticated account's identifier, and its verified
// addresses when asked.
// githubAccept is the vendor media type GitHub's REST API expects; unrelated
// to any other provider sharing getJSON below.
const githubAccept = "application/vnd.github+json"

func fetchProfile(ctx context.Context, client *http.Client, withEmails bool) (*Profile, error) {
	var user githubUser
	if err := getJSON(ctx, client, "https://api.github.com/user", githubAccept, &user); err != nil {
		return nil, fmt.Errorf("read github profile: %w", err)
	}
	if user.ID == 0 {
		return nil, errors.New("github returned a profile without an id")
	}

	profile := &Profile{ProviderUserID: fmt.Sprintf("%d", user.ID)}
	if !withEmails {
		return profile, nil
	}

	var emails []githubEmail
	// A refused or revoked user:email scope is not fatal: it only means no
	// address matches, so the bootstrap does not fire and issuance continues
	// as an ordinary one.
	if err := getJSON(ctx, client, "https://api.github.com/user/emails", githubAccept, &emails); err != nil {
		return profile, nil
	}
	for _, entry := range emails {
		if entry.Verified && entry.Email != "" {
			profile.VerifiedEmails = append(profile.VerifiedEmails, entry.Email)
		}
	}

	return profile, nil
}

// getJSON GETs url with the already-authorized client and decodes a JSON
// response into dst. Shared by every provider in this package, each of which
// passes its own Accept value - GitHub's REST API is version-gated on a
// vendor media type, and nothing here should assume another provider's API
// wants the same one.
func getJSON(ctx context.Context, client *http.Client, url, accept string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", accept)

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
