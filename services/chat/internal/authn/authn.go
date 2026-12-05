// Package authn authenticates callers by asking the auth service who holds a
// token, over gRPC.
//
// It keeps the contract of the HTTP authclient middleware, because the reasons
// for that contract do not depend on the transport:
//
//   - The plaintext token stops here. It is hashed with SHA-256 and only the
//     digest is sent, so a compromise of auth, or of the link to it, cannot
//     yield a usable credential.
//   - No token state is cached. Auth is the single source of truth and its own
//     cache is invalidated by moderation immediately; a TTL here would keep a
//     banned token working against this service after it had stopped working
//     everywhere else.
//   - Refusals stay distinct. ErrInvalidToken (401) is "nobody has this
//     token"; ErrTokenSuspended (403) is "it is real, and on hold";
//     ErrAuthService (503) is "auth could not say". An outage must never look
//     like an unauthenticated caller.
package authn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/api/httpx"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/auth/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrInvalidToken means auth answered definitively: no token has this
	// hash. Never retried.
	ErrInvalidToken = errors.New("invalid token")
	// ErrTokenSuspended means the token is real but suspended or revoked. The
	// Identity returned with it still names the actor. Never retried.
	ErrTokenSuspended = errors.New("token suspended or revoked")
	// ErrVerifyRequest means auth rejected the request as malformed. That is
	// this package's bug, not the caller's, so it surfaces as a 500 rather
	// than hiding inside an auth-outage 503.
	ErrVerifyRequest = errors.New("malformed verify request")
	// ErrAuthService means auth could not give an answer. Callers get 503.
	ErrAuthService = errors.New("auth service unavailable")
)

// maxRetryCount bounds the exponential backoff shift so the computed delay
// cannot overflow time.Duration.
const maxRetryCount = 16

// Identity is the verified caller.
//
// ID is the token's ID, not its owner's, and it is what every record in this
// service is keyed on. Authorization hangs off the token rather than the
// account, so two tokens belonging to one person are two different actors.
type Identity struct {
	ID          uuid.UUID
	Permissions []string
}

// Can reports whether the token carries the named permission.
func (i Identity) Can(name string) bool {
	return slices.Contains(i.Permissions, name)
}

// Verifier is what this service asks auth: who holds a credential, and whether
// an actor ID names anybody. *Client is the real one; the interface exists so
// handlers and sockets can be tested without auth.
type Verifier interface {
	// Verify resolves a plaintext token.
	Verify(ctx context.Context, token string) (Identity, error)
	// VerifyHash resolves a digest produced by HashToken. A long-lived socket
	// keeps the hash, not the token, to re-verify with.
	VerifyHash(ctx context.Context, hash string) (Identity, error)
	// TokenExists reports whether a token with this ID exists - issued, not
	// deleted - so an actor someone else named can be refused when it names
	// nobody. ErrAuthService when auth cannot say.
	TokenExists(ctx context.Context, id uuid.UUID) (bool, error)
}

// Config tunes a Client. Zero values fall back to the documented defaults.
type Config struct {
	// Timeout bounds one verify attempt, not the whole retry sequence: a
	// shared deadline makes retries useless in the case they exist for, since
	// the first attempt burns the budget and every retry starts expired.
	// Defaults to 500ms.
	Timeout time.Duration
	// RetryCount is the number of retries after the first attempt, applied
	// only to ErrAuthService. Defaults to 0.
	RetryCount int
	// RetryBackoff is the delay before the first retry, doubled each time.
	// Defaults to 50ms.
	RetryBackoff time.Duration
}

// Client verifies tokens against the auth service.
type Client struct {
	rpc          authv1.AuthServiceClient
	timeout      time.Duration
	retryCount   int
	retryBackoff time.Duration
}

// New builds a Client over an AuthService stub.
func New(rpc authv1.AuthServiceClient, cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	backoff := cfg.RetryBackoff
	if backoff <= 0 {
		backoff = 50 * time.Millisecond
	}
	return &Client{
		rpc:          rpc,
		timeout:      timeout,
		retryCount:   min(max(0, cfg.RetryCount), maxRetryCount),
		retryBackoff: backoff,
	}
}

// HashToken digests a plaintext token the way auth stores it: lowercase hex
// SHA-256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Verify hashes the token and resolves it.
func (c *Client) Verify(ctx context.Context, token string) (Identity, error) {
	return c.VerifyHash(ctx, HashToken(token))
}

// VerifyHash resolves a token hash, retrying only service failures. On
// ErrTokenSuspended the returned Identity still names the actor; on every
// other error it is the zero value.
func (c *Client) VerifyHash(ctx context.Context, hash string) (Identity, error) {
	var identity Identity
	err := c.withRetries(ctx, "verify", func(ctx context.Context) error {
		var err error
		identity, err = c.verifyOnce(ctx, hash)
		return err
	})
	if err != nil && !errors.Is(err, ErrTokenSuspended) {
		return Identity{}, err
	}
	return identity, err
}

// TokenExists asks auth whether a token with this ID exists, retrying service
// failures as VerifyHash does.
func (c *Client) TokenExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var exists bool
	err := c.withRetries(ctx, "token lookup", func(ctx context.Context) error {
		resp, err := c.rpc.TokenExists(ctx, &authv1.TokenExistsRequest{Id: id.String()})
		switch status.Code(err) {
		case codes.OK:
			exists = resp.GetExists()
			return nil
		case codes.InvalidArgument:
			return fmt.Errorf("auth rejected token lookup: %w", ErrVerifyRequest)
		default:
			return fmt.Errorf("token lookup failed (%s): %w", status.Code(err), ErrAuthService)
		}
	})
	return exists, err
}

// withRetries makes one call per attempt, each under its own timeout, and
// retries only ErrAuthService. Anything else is an answer auth already gave,
// or a request it could not parse, and asking again cannot change either.
func (c *Client) withRetries(ctx context.Context, what string, once func(context.Context) error) error {
	var lastErr error
	for attempt := 0; attempt <= c.retryCount; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(c.retryBackoff * time.Duration(1<<(attempt-1)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("%s aborted: %w: %w", what, ctx.Err(), ErrAuthService)
			case <-timer.C:
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		err := once(attemptCtx)
		cancel()

		if err == nil || !errors.Is(err, ErrAuthService) {
			return err
		}
		// The inbound request was cancelled: nobody is waiting for a retry.
		if ctx.Err() != nil {
			return fmt.Errorf("%s aborted: %w: %w", what, ctx.Err(), ErrAuthService)
		}
		lastErr = err
	}
	return lastErr
}

func (c *Client) verifyOnce(ctx context.Context, hash string) (Identity, error) {
	resp, err := c.rpc.VerifyToken(ctx, &authv1.VerifyTokenRequest{Hash: hash})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			return Identity{}, ErrInvalidToken
		case codes.InvalidArgument:
			return Identity{}, fmt.Errorf("auth rejected verify request: %w", ErrVerifyRequest)
		default:
			return Identity{}, fmt.Errorf("verify failed (%s): %w", status.Code(err), ErrAuthService)
		}
	}

	id, err := uuid.Parse(resp.GetId())
	if err != nil {
		// An answer with no usable identity is not an answer; fail closed.
		return Identity{}, fmt.Errorf("verify returned an unusable token id: %w", ErrAuthService)
	}
	identity := Identity{ID: id, Permissions: resp.GetPermissions()}
	if !resp.GetUsable() {
		return identity, ErrTokenSuspended
	}
	return identity, nil
}

// BearerToken extracts the token from an Authorization header value.
func BearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return parts[1], true
}

type contextKey struct{}

// WithIdentity returns ctx carrying the verified caller.
func WithIdentity(ctx context.Context, identity Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, identity)
}

// FromContext returns the caller Require verified. ok is false on a route that
// did not pass through it.
func FromContext(ctx context.Context) (Identity, bool) {
	identity, ok := ctx.Value(contextKey{}).(Identity)
	return identity, ok
}

// Require returns middleware that admits only requests carrying a usable
// token, and injects the Identity for the handlers behind it.
func Require(v Verifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := BearerToken(r.Header.Get("Authorization"))
			if !ok {
				// Refused locally: a missing or malformed header is not worth
				// an auth round trip.
				WriteError(w, ErrInvalidToken)
				return
			}

			identity, err := v.Verify(r.Context(), token)
			if err != nil {
				// The caller hung up; there is nobody left to answer.
				if r.Context().Err() != nil {
					return
				}
				WriteError(w, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), identity)))
		})
	}
}

// WriteError writes the HTTP response for a verify failure.
func WriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidToken):
		w.Header().Set("WWW-Authenticate", "Bearer")
		httpx.WriteError(w, http.StatusUnauthorized, "a valid API token is required")
	case errors.Is(err, ErrTokenSuspended):
		// Named, not merely refused: the holder can act on a suspension.
		httpx.WriteError(w, http.StatusForbidden, "this token is suspended or revoked")
	case errors.Is(err, ErrVerifyRequest):
		httpx.WriteError(w, http.StatusInternalServerError, "internal server error")
	default:
		httpx.WriteError(w, http.StatusServiceUnavailable, "authentication service unavailable")
	}
}
