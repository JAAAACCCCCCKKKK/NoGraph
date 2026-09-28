package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/endpoints"
)

// ProviderGoogle is the value stored in models.OAuthIdentity.Provider.
const ProviderGoogle = "google"

// googleUserInfoURL is Google's OpenID Connect userinfo endpoint. It reports
// the authenticated account's stable subject identifier and, when the email
// scope was granted, its primary address and whether Google itself has
// verified it.
const googleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

// Google drives the Google OAuth2 / OpenID Connect authorization-code flow.
// It exists to satisfy exactly the same Provider shape GitHub does: one round
// trip that ends in a stable identifier, never a session and never anything
// else about the account.
type Google struct {
	cfg *oauth2.Config

	// withEmails makes Authenticate read the account's verified address. Off
	// unless something actually needs it, for the same reason as GitHub's
	// withEmails: the ordinary consent prompt should ask for nothing beyond
	// identification.
	withEmails bool
}

// NewGoogle builds the provider from credentials supplied by the environment.
// redirectURL must match an "Authorized redirect URI" registered on the
// Google OAuth client exactly, including scheme and port.
//
// withEmails adds the "email" scope. Pass it only while the bootstrap
// superuser is configured for Google: it widens what the consent screen asks
// for, and the address it returns must never leave this process.
func NewGoogle(clientID, clientSecret, redirectURL string, withEmails bool) *Google {
	// Unlike GitHub's empty default scope set, "openid" is not optional here:
	// Google only hands back a stable account identifier (the "sub" claim)
	// through the OpenID Connect userinfo endpoint, which requires it.
	scopes := []string{"openid"}
	if withEmails {
		scopes = append(scopes, "email")
	}

	return &Google{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Scopes:       scopes,
			Endpoint:     endpoints.Google,
		},
		withEmails: withEmails,
	}
}

// Name is the value stored in models.OAuthIdentity.Provider and the path
// segment this provider is mounted under.
func (g *Google) Name() string { return ProviderGoogle }

// DisplayName is the human-readable form used in messages a caller sees.
func (g *Google) DisplayName() string { return "Google" }

// AuthCodeURL is where the browser should be sent to begin authorization.
// state is echoed back to the callback and must be verified there.
func (g *Google) AuthCodeURL(state string) string {
	return g.cfg.AuthCodeURL(state)
}

// Authenticate trades an authorization code for the account's profile.
func (g *Google) Authenticate(ctx context.Context, code string) (*Profile, error) {
	token, err := g.cfg.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("exchange authorization code: %w", err)
	}
	return fetchGoogleProfile(ctx, g.cfg.Client(ctx, token), g.withEmails)
}

// googleUserInfo is the subset of the OpenID Connect userinfo response that
// matters here: the immutable subject identifier, and the address alongside
// whether Google itself considers it verified. Anything else in the response
// (name, picture, locale, ...) is deliberately never decoded, for the same
// reason GitHub's login and name never are.
type googleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
}

// fetchGoogleProfile reads the authenticated account's identifier, and its
// verified address when asked.
func fetchGoogleProfile(ctx context.Context, client *http.Client, withEmails bool) (*Profile, error) {
	var info googleUserInfo
	if err := getJSON(ctx, client, googleUserInfoURL, "application/json", &info); err != nil {
		return nil, fmt.Errorf("read google userinfo: %w", err)
	}
	if info.Sub == "" {
		return nil, errors.New("google returned a profile without a sub")
	}

	profile := &Profile{ProviderUserID: info.Sub}
	// Unverified addresses are dropped rather than returned, exactly as for
	// GitHub: only Google's own verification makes matching on an address
	// safe at all.
	if withEmails && info.EmailVerified && info.Email != "" {
		profile.VerifiedEmails = []string{info.Email}
	}

	return profile, nil
}

var _ Provider = (*Google)(nil)
