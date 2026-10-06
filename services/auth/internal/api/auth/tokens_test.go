package auth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	"github.com/google/uuid"
)

// TestTokenSummaryNeverCarriesSecret is the important one: tokenSummary is what
// GET /auth/tokens returns, and it must be impossible for a hash to reach a
// client through it.
func TestTokenSummaryNeverCarriesSecret(t *testing.T) {
	record := models.APIToken{
		ID:        uuid.New(),
		UserID:    uuid.New(),
		Name:      "laptop",
		Prefix:    "ngp_A1b2C3d4",
		TokenHash: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		CreatedAt: time.Now().UTC(),
	}

	encoded, err := json.Marshal(summarize(record, []string{models.PermTokensRevoke}))
	if err != nil {
		t.Fatalf("marshalling summary: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decoding summary: %v", err)
	}

	if _, present := decoded["token_hash"]; present {
		t.Error("summary exposes token_hash")
	}
	if _, present := decoded["token"]; present {
		t.Error("summary exposes a token field")
	}
	for key, value := range decoded {
		if s, isString := value.(string); isString && s == record.TokenHash {
			t.Errorf("field %q leaks the token hash", key)
		}
	}

	// The prefix is intentionally present — it is what lets a UI tell tokens
	// apart — but it must remain a strict prefix, not the whole secret.
	if decoded["prefix"] != record.Prefix {
		t.Errorf("expected prefix %q, got %v", record.Prefix, decoded["prefix"])
	}
}

// TestAPITokenModelExcludesHash guards the json:"-" tag on the model itself,
// in case a handler ever serializes models.APIToken directly.
func TestAPITokenModelExcludesHash(t *testing.T) {
	encoded, err := json.Marshal(models.APIToken{TokenHash: "sensitive"})
	if err != nil {
		t.Fatalf("marshalling token: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decoding token: %v", err)
	}
	if _, present := decoded["token_hash"]; present {
		t.Fatal("models.APIToken serializes its hash; the json:\"-\" tag is load-bearing")
	}
}

// TestLivenessPredicates covers both halves of a distinction that is easy to
// collapse: IsMutable is the authentication gate and answers only to
// revocation, while IsUsable additionally answers to suspension and gates the
// routes behind authz.RequireUsable.
//
// Every case names both expectations, so a change that quietly makes one
// predicate track the other fails here. Age is deliberately not a factor in
// either.
func TestLivenessPredicates(t *testing.T) {
	past := time.Now().UTC().Add(-time.Hour)

	cases := []struct {
		name        string
		token       models.APIToken
		want        bool
		wantMutable bool
	}{
		{"live", models.APIToken{}, true, true},
		{"ancient but live", models.APIToken{CreatedAt: time.Now().UTC().AddDate(-10, 0, 0)}, true, true},
		{"revoked", models.APIToken{RevokedAt: &past}, false, false},
		// The load-bearing row: a suspended token is NOT usable but IS still
		// able to authenticate. Collapsing these two into one predicate turns
		// every suspension into an opaque 401.
		{"suspended", models.APIToken{Suspended: true}, false, true},
		{"suspended but never revoked", models.APIToken{Suspended: true, RevokedAt: nil}, false, true},
		// Revoking sets Suspended too, so this is the shape a revoked row
		// actually has on disk. Neither flag may mask the other.
		{"suspended and revoked", models.APIToken{Suspended: true, RevokedAt: &past}, false, false},
		// A row revoked before migration 000007, or straight in the database:
		// revocation alone still has to be decisive for both predicates.
		{"revoked but not suspended", models.APIToken{Suspended: false, RevokedAt: &past}, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.token.IsUsable(); got != tc.want {
				t.Errorf("IsUsable = %v, want %v", got, tc.want)
			}
			if got := tc.token.IsMutable(); got != tc.wantMutable {
				t.Errorf("IsMutable = %v, want %v", got, tc.wantMutable)
			}
		})
	}
}
