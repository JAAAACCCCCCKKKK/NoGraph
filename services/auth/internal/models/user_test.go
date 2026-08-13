package models

import (
	"sync"
	"testing"

	"gorm.io/gorm/schema"
)

// TestOAuthIdentityProviderUnique guards the invariant that a provider account
// maps to at most one user: Provider and ProviderUserID must resolve to a
// single composite UNIQUE index, not two independent ones.
func TestOAuthIdentityProviderUnique(t *testing.T) {
	s, err := schema.Parse(&OAuthIdentity{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatalf("failed to parse schema: %v", err)
	}

	if s.Table != "oauth_identities" {
		t.Errorf("expected table %q, got %q", "oauth_identities", s.Table)
	}

	const indexName = "idx_oauth_identities_provider_user"
	var idx *schema.Index
	for _, candidate := range s.ParseIndexes() {
		if candidate.Name == indexName {
			idx = candidate
			break
		}
	}
	if idx == nil {
		t.Fatalf("index %q not found on OAuthIdentity", indexName)
	}

	if idx.Class != "UNIQUE" {
		t.Errorf("expected index %q to be UNIQUE, got %q", indexName, idx.Class)
	}

	got := make([]string, 0, len(idx.Fields))
	for _, f := range idx.Fields {
		got = append(got, f.DBName)
	}
	want := []string{"provider", "provider_user_id"}
	if len(got) != len(want) {
		t.Fatalf("expected index on %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected index on %v, got %v", want, got)
		}
	}
}
