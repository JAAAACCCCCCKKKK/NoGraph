// Package authntest provides a stand-in for the auth service, for tests of
// anything that authenticates callers. It is imported only from _test.go
// files.
package authntest

import (
	"context"
	"sync"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/authn"
	"github.com/google/uuid"
)

// Fake is an authn.Verifier backed by a map of tokens. The zero value is not
// usable; call New.
type Fake struct {
	mu        sync.Mutex
	byHash    map[string]authn.Identity
	suspended map[string]bool
	down      bool
	verifies  int
	// lookupsDown fails TokenExists alone: auth answering one call and not
	// the next, so a test can reach what happens after a caller is verified.
	lookupsDown bool
}

// New returns a Fake that knows no tokens.
func New() *Fake {
	return &Fake{byHash: map[string]authn.Identity{}, suspended: map[string]bool{}}
}

// Issue registers a token carrying the given permissions and returns the
// actor it names.
func (f *Fake) Issue(token string, permissions ...string) authn.Identity {
	f.mu.Lock()
	defer f.mu.Unlock()

	identity := authn.Identity{ID: uuid.New(), Permissions: permissions}
	f.byHash[authn.HashToken(token)] = identity
	return identity
}

// Suspend makes a token answer as suspended from now on.
func (f *Fake) Suspend(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended[authn.HashToken(token)] = true
}

// Delete makes a token unknown from now on.
func (f *Fake) Delete(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byHash, authn.HashToken(token))
}

// SetDown makes every verify fail as though auth were unreachable.
func (f *Fake) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// SetLookupsDown makes TokenExists fail as though auth were unreachable,
// while tokens still verify.
func (f *Fake) SetLookupsDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookupsDown = down
}

// Verifies reports how many times a token has been verified, answered or
// not. A test uses it to know that a check it caused has happened.
func (f *Fake) Verifies() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.verifies
}

// Verify implements authn.Verifier.
func (f *Fake) Verify(ctx context.Context, token string) (authn.Identity, error) {
	return f.VerifyHash(ctx, authn.HashToken(token))
}

// VerifyHash implements authn.Verifier.
func (f *Fake) VerifyHash(_ context.Context, hash string) (authn.Identity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.verifies++
	if f.down {
		return authn.Identity{}, authn.ErrAuthService
	}
	identity, ok := f.byHash[hash]
	if !ok {
		return authn.Identity{}, authn.ErrInvalidToken
	}
	if f.suspended[hash] {
		return identity, authn.ErrTokenSuspended
	}
	return identity, nil
}

// TokenExists implements authn.Verifier: a token exists from Issue until
// Delete, suspended or not.
func (f *Fake) TokenExists(_ context.Context, id uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.down || f.lookupsDown {
		return false, authn.ErrAuthService
	}
	for _, identity := range f.byHash {
		if identity.ID == id {
			return true, nil
		}
	}
	return false, nil
}
