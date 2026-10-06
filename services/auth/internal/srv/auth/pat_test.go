package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestNewPATIsUniqueAndPrefixed(t *testing.T) {
	seen := make(map[string]bool)

	for i := 0; i < 100; i++ {
		pat, err := NewPAT()
		if err != nil {
			t.Fatalf("minting token: %v", err)
		}

		if !strings.HasPrefix(pat.Plaintext, TokenPrefix) {
			t.Fatalf("expected %q prefix, got %q", TokenPrefix, pat.Plaintext)
		}
		if !strings.HasPrefix(pat.Plaintext, pat.Prefix) {
			t.Fatalf("display prefix %q is not a prefix of the token", pat.Prefix)
		}
		// The stored prefix must not be enough to reconstruct the secret.
		if len(pat.Prefix) >= len(pat.Plaintext) {
			t.Fatal("display prefix leaks the whole token")
		}
		if seen[pat.Plaintext] {
			t.Fatal("minted a duplicate token")
		}
		seen[pat.Plaintext] = true
	}
}

func TestHashTokenIsStableAndDistinct(t *testing.T) {
	a, err := NewPAT()
	if err != nil {
		t.Fatalf("minting token: %v", err)
	}
	b, err := NewPAT()
	if err != nil {
		t.Fatalf("minting token: %v", err)
	}

	if HashToken(a.Plaintext) != a.Hash {
		t.Error("hashing the plaintext did not reproduce the stored hash")
	}
	if a.Hash == b.Hash {
		t.Error("distinct tokens produced the same hash")
	}
	if len(a.Hash) != 64 {
		t.Errorf("expected a 64-char sha256 hex digest, got %d chars", len(a.Hash))
	}
	if strings.Contains(a.Hash, a.Plaintext) {
		t.Error("hash contains the plaintext")
	}
}

func TestParseBearer(t *testing.T) {
	pat, err := NewPAT()
	if err != nil {
		t.Fatalf("minting token: %v", err)
	}

	t.Run("accepts a well-formed header", func(t *testing.T) {
		got, err := ParseBearer("Bearer " + pat.Plaintext)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != pat.Plaintext {
			t.Errorf("expected %q, got %q", pat.Plaintext, got)
		}
	})

	t.Run("scheme is case-insensitive", func(t *testing.T) {
		if _, err := ParseBearer("bearer " + pat.Plaintext); err != nil {
			t.Errorf("expected lowercase scheme to parse, got %v", err)
		}
	})

	rejected := map[string]string{
		"empty":          "",
		"no scheme":      pat.Plaintext,
		"wrong scheme":   "Basic " + pat.Plaintext,
		"scheme only":    "Bearer ",
		"foreign token":  "Bearer abc123",
		"missing prefix": "Bearer " + strings.TrimPrefix(pat.Plaintext, TokenPrefix),
	}
	for name, header := range rejected {
		t.Run("rejects "+name, func(t *testing.T) {
			if _, err := ParseBearer(header); !errors.Is(err, ErrMalformedToken) {
				t.Fatalf("expected ErrMalformedToken, got %v", err)
			}
		})
	}
}
