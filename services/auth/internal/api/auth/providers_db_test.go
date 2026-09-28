package auth

import (
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
)

// TestResolveUserIsIndependentPerProvider is the cross-provider counterpart to
// TestResolveUserIsIdempotent: the same provider_user_id string arriving under
// two different providers must never be treated as the same account. Nothing
// about the two providers' identifiers is comparable - GitHub's is a numeric
// account ID, Google's is an opaque "sub" - so a collision here would only
// ever be a coincidence, and letting it merge accounts would let a stranger
// inherit someone else's quota, ceiling and tokens.
func TestResolveUserIsIndependentPerProvider(t *testing.T) {
	s, db := dbServer(t)

	profile := &srvauth.Profile{ProviderUserID: "555555"}

	viaGitHub, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", profile)
	if err != nil {
		t.Fatalf("resolving via github: %v", err)
	}
	viaGoogle, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, "", profile)
	if err != nil {
		t.Fatalf("resolving via google: %v", err)
	}

	if viaGitHub.User.ID == viaGoogle.User.ID {
		t.Fatal("the same provider_user_id under two providers resolved to one account")
	}

	var users int64
	if err := db.Model(&models.User{}).Count(&users).Error; err != nil {
		t.Fatalf("counting users: %v", err)
	}
	if users != 2 {
		t.Errorf("expected exactly 2 users, got %d", users)
	}

	// Repeating each provider's login must still find its own account, not
	// the other provider's.
	again, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", profile)
	if err != nil {
		t.Fatalf("resolving via github again: %v", err)
	}
	if again.User.ID != viaGitHub.User.ID {
		t.Error("a repeat github login did not find the github account")
	}
}

// TestBootstrapEmailsAreProviderScoped is the DB-backed version of what
// TestProvidersCarryTheirOwnBootstrapEmail checks structurally: an account
// created through one provider must be bootstrapped only by that provider's
// own configured address, even when the other provider's variable happens to
// be set to the very same string. This is what stops a deployment that
// configures both FIRST_SUPERUSER_GITHUB_EMAIL and FIRST_SUPERUSER_GOOGLE_EMAIL
// from accidentally cross-wiring the two.
func TestBootstrapEmailsAreProviderScoped(t *testing.T) {
	s, _ := dbServer(t)

	profile := &srvauth.Profile{
		ProviderUserID: "700001",
		VerifiedEmails: []string{bootstrapEmail},
	}

	t.Run("google email unset: a matching address via google does not bootstrap", func(t *testing.T) {
		resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, "", profile)
		if err != nil {
			t.Fatalf("resolving user: %v", err)
		}
		if resolved.Bootstrapped {
			t.Fatal("bootstrap fired with no google address configured")
		}
	})

	t.Run("google email set: the same account is bootstrapped once configured", func(t *testing.T) {
		// The account already exists from the sub-test above, so this proves
		// bootstrap fires only at creation even across a config change - the
		// same guarantee TestBootstrapFiresOnlyOnAccountCreation pins for
		// GitHub.
		resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, bootstrapEmail, profile)
		if err != nil {
			t.Fatalf("resolving user: %v", err)
		}
		if resolved.Bootstrapped {
			t.Fatal("bootstrap must not fire for an account that already exists")
		}
		if got := ceilingOf(t, s, resolved.User); len(got) != 0 {
			t.Fatalf("expected an empty ceiling, got %v", got)
		}
	})

	t.Run("a brand new google account bootstraps once the google address is configured", func(t *testing.T) {
		fresh := &srvauth.Profile{
			ProviderUserID: "700002",
			VerifiedEmails: []string{bootstrapEmail},
		}
		resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, bootstrapEmail, fresh)
		if err != nil {
			t.Fatalf("resolving user: %v", err)
		}
		if !resolved.Bootstrapped {
			t.Fatal("expected the bootstrap to fire for a matching verified address")
		}
	})

	t.Run("the github address does not bootstrap a matching google profile", func(t *testing.T) {
		fresh := &srvauth.Profile{
			ProviderUserID: "700003",
			VerifiedEmails: []string{bootstrapEmail},
		}
		// Simulates a deployment where FIRST_SUPERUSER_GITHUB_EMAIL is set to
		// bootstrapEmail but FIRST_SUPERUSER_GOOGLE_EMAIL is not: the github
		// address must never reach a google resolution.
		resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, "", fresh)
		if err != nil {
			t.Fatalf("resolving user: %v", err)
		}
		if resolved.Bootstrapped {
			t.Fatal("a github-only bootstrap address must not bootstrap a google account")
		}
	})
}

// TestIssueTokenIsIdenticalAcrossProviders is the "same anonymous token logic"
// guarantee itself: once resolveUser has produced a User, everything
// downstream - quota, permission grants, hashing - is provider-agnostic, so a
// token minted for a Google-resolved account looks exactly like one minted
// for a GitHub-resolved account.
func TestIssueTokenIsIdenticalAcrossProviders(t *testing.T) {
	s, db := dbServer(t)

	githubProfile := &srvauth.Profile{ProviderUserID: "800001"}
	googleProfile := &srvauth.Profile{ProviderUserID: "800002"}

	githubUser, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", githubProfile)
	if err != nil {
		t.Fatalf("resolving github user: %v", err)
	}
	googleUser, err := s.resolveUser(t.Context(), srvauth.ProviderGoogle, "", googleProfile)
	if err != nil {
		t.Fatalf("resolving google user: %v", err)
	}

	githubPAT, githubGranted, err := s.issueToken(t.Context(), githubUser.User.ID, issueIntent{Name: "from github"})
	if err != nil {
		t.Fatalf("issuing token for github user: %v", err)
	}
	googlePAT, googleGranted, err := s.issueToken(t.Context(), googleUser.User.ID, issueIntent{Name: "from google"})
	if err != nil {
		t.Fatalf("issuing token for google user: %v", err)
	}

	if len(githubGranted) != 0 || len(googleGranted) != 0 {
		t.Fatalf("expected empty permission sets for both, got %v and %v", githubGranted, googleGranted)
	}

	for _, pat := range []*srvauth.Secret{githubPAT, googlePAT} {
		var stored models.APIToken
		if err := db.Where("token_hash = ?", srvauth.HashToken(pat.Plaintext)).First(&stored).Error; err != nil {
			t.Fatalf("loading stored token: %v", err)
		}
		if stored.TokenHash != srvauth.HashToken(pat.Plaintext) {
			t.Error("stored hash does not match the issued token")
		}
	}
}
