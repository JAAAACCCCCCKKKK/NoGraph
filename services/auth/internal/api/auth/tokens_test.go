package auth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph/internal/models"
	"github.com/google/uuid"
)

// TestTokenSummaryNeverCarriesSecret is the important one: tokenSummary is what
// GET /auth/tokens returns, and it must be impossible for a hash to reach a
// client through it.
func TestTokenSummaryNeverCarriesSecret(t *testing.T) {
	expires := time.Now().UTC().Add(time.Hour)
	record := models.APIToken{
		ID:        uuid.New(),
		UserID:    uuid.New(),
		Name:      "laptop",
		Prefix:    "ngp_A1b2C3d4",
		TokenHash: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		CreatedAt: time.Now().UTC(),
		ExpiresAt: &expires,
	}

	encoded, err := json.Marshal(summarize(record))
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

func TestIsUsable(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	cases := []struct {
		name  string
		token models.APIToken
		want  bool
	}{
		{"live, no expiry", models.APIToken{}, true},
		{"live, future expiry", models.APIToken{ExpiresAt: &future}, true},
		{"expired", models.APIToken{ExpiresAt: &past}, false},
		{"revoked", models.APIToken{RevokedAt: &past}, false},
		{"revoked and expired", models.APIToken{RevokedAt: &past, ExpiresAt: &past}, false},
		{"expiring exactly now", models.APIToken{ExpiresAt: &now}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.token.IsUsable(now); got != tc.want {
				t.Errorf("IsUsable = %v, want %v", got, tc.want)
			}
		})
	}
}
