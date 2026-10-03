package auth

import (
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
)

const bootstrapEmail = "founder@example.com"

// ceilingOf returns an account's granted permission names.
func ceilingOf(t *testing.T, s *Handler, user *models.User) []string {
	t.Helper()

	names, err := s.accountPermissions(t.Context(), user.ID)
	if err != nil {
		t.Fatalf("loading ceiling: %v", err)
	}
	return names
}

// TestBootstrapGrantsFirstSuperuser is the happy path: a brand new account
// whose provider reports the configured address, verified, comes into existence
// already holding the whole catalog.
func TestBootstrapGrantsFirstSuperuser(t *testing.T) {
	s, db := dbServer(t)
	s.Cfg.FirstSuperuserGitHubEmail = bootstrapEmail

	// Counted rather than hard-coded: "the whole catalog" has to keep meaning
	// that as migrations add permissions for other services.
	var catalog int64
	if err := db.Model(&models.Permission{}).Count(&catalog).Error; err != nil {
		t.Fatalf("counting the catalog: %v", err)
	}

	profile := &srvauth.Profile{
		ProviderUserID: "500001",
		VerifiedEmails: []string{"other@example.com", bootstrapEmail},
	}

	resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile)
	if err != nil {
		t.Fatalf("resolving user: %v", err)
	}
	if !resolved.Bootstrapped {
		t.Fatal("expected the bootstrap to fire for a matching verified address")
	}

	got := ceilingOf(t, s, resolved.User)
	if int64(len(got)) != catalog {
		t.Fatalf("expected the whole catalog (%d) on the ceiling, got %v", catalog, got)
	}

	// The token issued by that same request carries what was granted.
	_, granted, err := s.issueToken(t.Context(), resolved.User.ID, issueIntent{
		Name: "bootstrap", Permissions: got,
	})
	if err != nil {
		t.Fatalf("issuing bootstrap token: %v", err)
	}
	if int64(len(granted)) != catalog {
		t.Fatalf("expected the bootstrap token to carry the whole catalog (%d), got %v", catalog, granted)
	}
}

// TestBootstrapIgnoresUnverifiedEmail is the security case. Anyone may add any
// address to a GitHub account; only control of the mailbox verifies it. Matching
// an unverified address would let a stranger claim the superuser by typing
// someone else's email into their own profile.
func TestBootstrapIgnoresUnverifiedEmail(t *testing.T) {
	s, _ := dbServer(t)
	s.Cfg.FirstSuperuserGitHubEmail = bootstrapEmail

	// srv/auth drops unverified addresses before they reach here, so an
	// impostor's profile simply does not carry the address at all.
	impostor := &srvauth.Profile{ProviderUserID: "500002"}

	resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, impostor)
	if err != nil {
		t.Fatalf("resolving user: %v", err)
	}
	if resolved.Bootstrapped {
		t.Fatal("an unverified address must not bootstrap a superuser")
	}
	if got := ceilingOf(t, s, resolved.User); len(got) != 0 {
		t.Fatalf("expected an empty ceiling, got %v", got)
	}
}

// TestBootstrapFiresOnlyOnAccountCreation stops the variable from becoming a
// standing privilege escalation: once the account exists, matching the address
// again must change nothing.
func TestBootstrapFiresOnlyOnAccountCreation(t *testing.T) {
	s, db := dbServer(t)
	profile := &srvauth.Profile{
		ProviderUserID: "500003",
		VerifiedEmails: []string{bootstrapEmail},
	}

	// First request: bootstrap disabled, so an ordinary account is created.
	s.Cfg.FirstSuperuserGitHubEmail = ""
	first, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile)
	if err != nil {
		t.Fatalf("resolving user: %v", err)
	}
	if first.Bootstrapped {
		t.Fatal("bootstrap fired while unconfigured")
	}

	// Now configure it and come back with the same provider account.
	s.Cfg.FirstSuperuserGitHubEmail = bootstrapEmail
	again, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile)
	if err != nil {
		t.Fatalf("resolving user again: %v", err)
	}
	if again.User.ID != first.User.ID {
		t.Fatalf("expected the same account, got %s then %s", first.User.ID, again.User.ID)
	}
	if again.Bootstrapped {
		t.Fatal("bootstrap must fire only when the account is created")
	}
	if len(again.RecoveryCodes) != 0 {
		t.Error("recovery codes must be minted only when the account is created")
	}
	if got := ceilingOf(t, s, again.User); len(got) != 0 {
		t.Fatalf("an existing account must not be re-privileged, got %v", got)
	}

	// Nothing was written to the ceiling at all.
	var grants int64
	if err := db.Model(&models.UserPermission{}).Count(&grants).Error; err != nil {
		t.Fatalf("counting grants: %v", err)
	}
	if grants != 0 {
		t.Errorf("expected no grants, got %d", grants)
	}
}

// TestBootstrapIsInertWhenUnset covers the default deployment: no variable, no
// grant, and no user:email scope requested.
func TestBootstrapIsInertWhenUnset(t *testing.T) {
	s, _ := dbServer(t)
	s.Cfg.FirstSuperuserGitHubEmail = ""

	profile := &srvauth.Profile{
		ProviderUserID: "500004",
		VerifiedEmails: []string{bootstrapEmail},
	}

	resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile)
	if err != nil {
		t.Fatalf("resolving user: %v", err)
	}
	if resolved.Bootstrapped {
		t.Fatal("bootstrap fired with no address configured")
	}
	if got := ceilingOf(t, s, resolved.User); len(got) != 0 {
		t.Fatalf("expected an empty ceiling, got %v", got)
	}
}

// TestBootstrapStoresNoEmail is the anonymity guarantee. The address is matched
// in memory; nothing about it may reach the database.
func TestBootstrapStoresNoEmail(t *testing.T) {
	s, db := dbServer(t)
	s.Cfg.FirstSuperuserGitHubEmail = bootstrapEmail

	profile := &srvauth.Profile{
		ProviderUserID: "500005",
		VerifiedEmails: []string{bootstrapEmail},
	}
	if _, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile); err != nil {
		t.Fatalf("resolving user: %v", err)
	}

	// Sweep every text-ish column of every table for the address.
	var columns []struct {
		TableName  string
		ColumnName string
	}
	if err := db.Raw(`
		SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND data_type IN ('text', 'character varying', 'character')
	`).Scan(&columns).Error; err != nil {
		t.Fatalf("listing columns: %v", err)
	}

	for _, column := range columns {
		var hits int64
		query := `SELECT count(*) FROM "` + column.TableName + `" WHERE "` + column.ColumnName + `" ILIKE ?`
		if err := db.Raw(query, "%"+bootstrapEmail+"%").Scan(&hits).Error; err != nil {
			t.Fatalf("scanning %s.%s: %v", column.TableName, column.ColumnName, err)
		}
		if hits > 0 {
			t.Errorf("%s.%s stores the bootstrap email address", column.TableName, column.ColumnName)
		}
	}
}

// TestBootstrapSurvivesConcurrentCreation: the grant lives in the same
// transaction as the account, so the loser of the create race must not end up
// with a privileged account, nor a half-privileged one.
func TestBootstrapSurvivesConcurrentCreation(t *testing.T) {
	s, db := dbServer(t)
	s.Cfg.FirstSuperuserGitHubEmail = bootstrapEmail

	profile := &srvauth.Profile{
		ProviderUserID: "500006",
		VerifiedEmails: []string{bootstrapEmail},
	}

	const attempts = 8
	results := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			_, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, s.Cfg.FirstSuperuserGitHubEmail, profile)
			results <- err
		}()
	}
	for i := 0; i < attempts; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent resolve failed: %v", err)
		}
	}

	var users int64
	if err := db.Model(&models.User{}).Count(&users).Error; err != nil {
		t.Fatalf("counting users: %v", err)
	}
	if users != 1 {
		t.Fatalf("expected exactly 1 user, got %d", users)
	}

	// Exactly one catalog's worth of grants, not one per racing goroutine.
	var grants int64
	if err := db.Model(&models.UserPermission{}).Count(&grants).Error; err != nil {
		t.Fatalf("counting grants: %v", err)
	}
	var catalog int64
	if err := db.Model(&models.Permission{}).Count(&catalog).Error; err != nil {
		t.Fatalf("counting catalog: %v", err)
	}
	if grants != catalog {
		t.Errorf("expected %d grants, got %d", catalog, grants)
	}
}

// TestHasVerifiedEmailMatching pins the comparison rules without a database.
func TestHasVerifiedEmailMatching(t *testing.T) {
	profile := &srvauth.Profile{VerifiedEmails: []string{"Founder@Example.com"}}

	cases := map[string]bool{
		"Founder@Example.com":   true,
		"founder@example.com":   true,
		" founder@example.com ": true,
		"founder@example.co":    false,
		"":                      false,
		"other@example.com":     false,
	}
	for address, want := range cases {
		if got := profile.HasVerifiedEmail(address); got != want {
			t.Errorf("HasVerifiedEmail(%q) = %v, want %v", address, got, want)
		}
	}

	empty := &srvauth.Profile{}
	if empty.HasVerifiedEmail("founder@example.com") {
		t.Error("a profile with no verified addresses must match nothing")
	}
}
