package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	// TokenPrefix marks a NoGraph-Auth access token. A fixed, recognisable prefix
	// lets secret scanners and log filters spot a leaked credential.
	TokenPrefix = "ngp_"

	// HandoffPrefix marks a single-use OAuth handoff code. It is deliberately
	// distinct from TokenPrefix so the two can never be confused in a log, a
	// bug report, or a middleware that expects one and receives the other.
	HandoffPrefix = "ngh_"

	// RecoveryPrefix marks a recovery code, again distinct from the others so
	// the three can never be mistaken for one another.
	RecoveryPrefix = "ngr_"

	// tokenEntropyBytes is the secret length. 32 bytes is 256 bits, which is
	// far beyond brute-force reach.
	tokenEntropyBytes = 32

	// prefixDisplayLen is how much of the token stays in clear for display.
	// Short enough to reveal nothing useful, long enough to disambiguate.
	prefixDisplayLen = 12
)

// ErrMalformedToken means the credential was not even shaped like a token, so
// no database lookup is warranted.
var ErrMalformedToken = errors.New("malformed API token")

// Secret is a freshly minted credential. Plaintext exists only in memory, in
// the single response that hands it to the caller.
type Secret struct {
	Plaintext string
	Hash      string
	Prefix    string
}

// NewPAT mints a personal access token.
func NewPAT() (*Secret, error) { return newSecret(TokenPrefix) }

// NewHandoff mints a single-use code for the OAuth-to-SPA handoff.
func NewHandoff() (*Secret, error) { return newSecret(HandoffPrefix) }

// NewRecoveryCode mints one single-use account recovery code.
//
// It carries the same 256 bits as a token rather than the short, human-typed
// string recovery codes usually are. Short codes rely on rate limiting to stay
// safe, and this service has none: the recovery endpoints are unauthenticated
// by necessity, so the code itself has to be past brute-force reach.
func NewRecoveryCode() (*Secret, error) { return newSecret(RecoveryPrefix) }

func newSecret(prefix string) (*Secret, error) {
	buf := make([]byte, tokenEntropyBytes)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}

	plaintext := prefix + base64.RawURLEncoding.EncodeToString(buf)
	return &Secret{
		Plaintext: plaintext,
		Hash:      HashToken(plaintext),
		Prefix:    plaintext[:prefixDisplayLen],
	}, nil
}

// HashToken is SHA-256 rather than bcrypt/argon2 by design. Password hashing is
// deliberately slow because passwords are low-entropy and guessable; a 256-bit
// random token is neither, so there is nothing to slow an attacker down for.
// Authentication also needs a deterministic value to look up by unique index —
// a per-row salted comparison would mean scanning every token on every request.
func HashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// ParseBearer pulls the token out of an Authorization header value.
func ParseBearer(header string) (string, error) {
	const scheme = "bearer "
	if len(header) <= len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", ErrMalformedToken
	}

	token := strings.TrimSpace(header[len(scheme):])
	if !strings.HasPrefix(token, TokenPrefix) {
		return "", ErrMalformedToken
	}
	return token, nil
}
