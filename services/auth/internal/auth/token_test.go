package auth

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestTokenRoundTrip(t *testing.T) {
	issuer := NewTokenIssuer("test-secret", 3600)
	want := uuid.New()

	signed, err := issuer.Issue(want)
	if err != nil {
		t.Fatalf("issuing token: %v", err)
	}

	got, err := issuer.Parse(signed)
	if err != nil {
		t.Fatalf("parsing token: %v", err)
	}
	if got != want {
		t.Errorf("expected subject %s, got %s", want, got)
	}
}

func TestTokenRejectsWrongSecret(t *testing.T) {
	signed, err := NewTokenIssuer("real-secret", 3600).Issue(uuid.New())
	if err != nil {
		t.Fatalf("issuing token: %v", err)
	}

	if _, err := NewTokenIssuer("other-secret", 3600).Parse(signed); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestTokenRejectsExpired(t *testing.T) {
	// A negative TTL backdates ExpiresAt, so the token is born expired.
	issuer := NewTokenIssuer("test-secret", -3600)

	signed, err := issuer.Issue(uuid.New())
	if err != nil {
		t.Fatalf("issuing token: %v", err)
	}

	if _, err := issuer.Parse(signed); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for expired token, got %v", err)
	}
}

func TestTokenRejectsGarbage(t *testing.T) {
	if _, err := NewTokenIssuer("test-secret", 3600).Parse("not.a.token"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}
