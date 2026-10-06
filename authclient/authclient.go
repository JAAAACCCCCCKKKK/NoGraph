// Package authclient provides the shared authentication middleware used by
// every NoGraph business service.
//
// Tokens issued by the auth service are opaque (not JWTs) and cannot be
// verified locally, so each request is validated by calling the auth service's
// verify endpoint. The plaintext token never leaves this boundary: it is hashed
// with SHA-256 and only the digest is sent, so a compromise of auth, or of the
// link to it, cannot yield a usable credential.
//
// No token state is cached or persisted here: auth remains the single source of
// truth, and its own cache is invalidated by moderation immediately. A local
// TTL would keep a banned token working here after it had stopped working
// everywhere else.
//
// A verify failure is classified into four outcomes, so that a struggling auth
// service is never mistaken for an unauthenticated user and a moderated caller
// learns their access is on hold rather than that they are unknown:
// ErrInvalidToken (401), ErrTokenSuspended (403), ErrVerifyRequest (500, this
// package's own bug) and ErrAuthService (503).
package authclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

type contextKey string

const tokenContextKey contextKey = "authclient.token"

// maxVerifyBodyBytes caps how much of the verify response we are willing to
// read, so a misbehaving auth service cannot balloon a business service's heap.
const maxVerifyBodyBytes = 1 << 20

// maxRetryCount bounds the exponential backoff shift so the computed delay
// cannot overflow time.Duration.
const maxRetryCount = 16

var (
	// ErrInvalidToken means auth answered definitively: no token has this
	// hash. Callers get 401 and the request is not retried.
	ErrInvalidToken = errors.New("invalid token")
	// ErrTokenSuspended means the token is real but suspended or revoked.
	// Callers get 403 and the request is not retried. Auth distinguishes this
	// from ErrInvalidToken on purpose: a moderated user can act on "your
	// access is on hold" but not on "who are you".
	ErrTokenSuspended = errors.New("token suspended or revoked")
	// ErrVerifyRequest means auth rejected the request as malformed (400).
	// That is this package's bug, not the caller's, so it surfaces as a 500
	// rather than hiding inside an auth-outage 503, and it is never retried:
	// a request auth refuses to parse will be refused identically forever.
	ErrVerifyRequest = errors.New("malformed verify request")
	// ErrAuthService means auth could not give an answer (timeout, transport
	// failure, unexpected status or body). Callers get 503, never 401.
	ErrAuthService = errors.New("auth service unavailable")
	// ErrAuthThrottled means auth rate-limited this service (429). It wraps
	// ErrAuthService, so callers get 503 and existing errors.Is checks keep
	// working, but it is never retried: retrying a throttle is a feedback loop
	// that spends the very budget it is waiting on.
	//
	// Verify is rate-limited per IP, and a downstream service calling it once
	// per inbound request is a single IP. Seeing this in volume means auth's
	// budget for this service's egress address is too small for the
	// verify-per-request pattern, which is a change to make in auth, not here.
	ErrAuthThrottled = fmt.Errorf("auth service rate limited this caller: %w", ErrAuthService)
)

// Config holds the injectable settings for a Client. Every field except
// VerifyURL is optional and falls back to a documented default.
type Config struct {
	// VerifyURL is the auth service's verify endpoint. Required.
	VerifyURL string
	// Timeout bounds a single verify attempt, not the whole retry sequence.
	// Worst-case added latency is roughly
	// Timeout*(RetryCount+1) + sum(RetryBackoff*2^n).
	// Defaults to 500ms: auth answers a warm cache hit in single-digit
	// milliseconds, but a cold lookup that reaches the database has been
	// measured at ~142ms, and the default must not turn that into a 503.
	Timeout time.Duration
	// RetryCount is the number of retries after the first attempt. Retries
	// apply only to ErrAuthService failures; an invalid token, a suspended
	// token and a malformed request are never retried. Defaults to 0 and is
	// clamped to maxRetryCount.
	RetryCount int
	// RetryBackoff is the delay before the first retry, doubled for each
	// subsequent one. Defaults to 50ms.
	RetryBackoff time.Duration
	// HTTPClient defaults to http.DefaultClient. Supply your own to tune
	// connection pooling or transport settings.
	HTTPClient *http.Client
}

// TokenIdentity is the verified caller as reported by the auth service.
//
// ID is the *token's* ID, not the user's, and it is the identifier to key
// records on. Authorization hangs off the token rather than the account, so two
// tokens belonging to one person are two different actors with different
// powers; collapsing them to a user ID would silently widen both to the union
// of their permissions.
//
// Auth stores no personal data (no name, no email, not even from the OAuth
// provider), so a service that needs a display name must obtain it from the
// user, not from here.
type TokenIdentity struct {
	ID          string   `json:"id"`
	Permissions []string `json:"permissions"`
}

// HasPermission reports whether the token carries the named permission.
func (t TokenIdentity) HasPermission(name string) bool {
	return slices.Contains(t.Permissions, name)
}

// verifyResponse is the body auth returns from POST /auth/verify. The 403
// carries the same shape as the 200 with "usable": false, so a refusing service
// can still name the actor in a log or an audit trail.
type verifyResponse struct {
	ID          string   `json:"id"`
	Usable      bool     `json:"usable"`
	Permissions []string `json:"permissions"`
}

func (v verifyResponse) identity() TokenIdentity {
	return TokenIdentity{ID: v.ID, Permissions: v.Permissions}
}

type verifyRequest struct {
	Hash string `json:"hash"`
}

// Client verifies bearer tokens against the auth service.
type Client struct {
	verifyURL    string
	timeout      time.Duration
	retryCount   int
	retryBackoff time.Duration
	httpClient   *http.Client
}

// New builds a Client, applying defaults and validating the configuration.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.VerifyURL) == "" {
		return nil, errors.New("verify URL is required")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}

	retryBackoff := cfg.RetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = 50 * time.Millisecond
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	return &Client{
		verifyURL:    cfg.VerifyURL,
		timeout:      timeout,
		retryCount:   min(max(0, cfg.RetryCount), maxRetryCount),
		retryBackoff: retryBackoff,
		httpClient:   httpClient,
	}, nil
}

// MustVerifyMiddleware is VerifyMiddleware for package-level wiring, panicking
// on a bad configuration instead of returning an error.
func MustVerifyMiddleware(cfg Config) func(http.Handler) http.Handler {
	mw, err := VerifyMiddleware(cfg)
	if err != nil {
		panic(err)
	}
	return mw
}

// VerifyMiddleware builds a Client from cfg and returns its middleware, so a
// service can register authentication in a single line.
func VerifyMiddleware(cfg Config) (func(http.Handler) http.Handler, error) {
	client, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return client.VerifyMiddleware(), nil
}

// VerifyMiddleware returns net/http middleware that extracts the bearer token,
// verifies it against auth, and injects the resulting TokenIdentity into the
// request context for downstream handlers. Unauthenticated requests are
// answered with 401 and never reach next; a suspended or revoked token yields
// 403; an auth outage yields 503.
func (c *Client) VerifyMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := bearerTokenFromHeader(r.Header.Get("Authorization"))
			if err != nil {
				unauthorized(w)
				return
			}

			ctx := r.Context()
			identity, err := c.Verify(ctx, token)
			if err == nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, tokenContextKey, identity)))
				return
			}

			switch {
			case errors.Is(err, ErrInvalidToken):
				unauthorized(w)
				return
			case errors.Is(err, ErrTokenSuspended):
				// Named, not merely refused: the holder can act on a
				// suspension, and a revoked token's owner can free the quota
				// slot and mint another.
				http.Error(w, "this token is suspended or revoked", http.StatusForbidden)
				return
			case errors.Is(err, ErrVerifyRequest):
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}

			// The caller hung up; there is nobody left to answer.
			if ctx.Err() != nil {
				return
			}

			http.Error(w, "authentication service unavailable", http.StatusServiceUnavailable)
		})
	}
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// Verify resolves a plaintext token against the auth service, retrying only
// service failures. On ErrTokenSuspended the returned TokenIdentity still names
// the actor, so a refusing caller can record who was turned away; on every
// other error it is the zero value.
func (c *Client) Verify(ctx context.Context, token string) (TokenIdentity, error) {
	hash := hashToken(token)

	var lastErr error
	for attempt := 0; attempt <= c.retryCount; attempt++ {
		if attempt > 0 {
			backoff := c.retryBackoff * time.Duration(1<<(attempt-1))
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return TokenIdentity{}, fmt.Errorf("verify aborted: %w: %w", ctx.Err(), ErrAuthService)
			case <-timer.C:
			}
		}

		// Each attempt gets its own timeout budget. Sharing one deadline
		// across attempts makes retries useless in the case they exist for:
		// the first attempt burns the whole budget and every retry then
		// starts already expired.
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		identity, err := c.verifyOnce(attemptCtx, hash)
		cancel()

		if err == nil {
			return identity, nil
		}
		// Terminal outcomes. Retrying cannot change an answer auth already
		// gave, cannot fix a request it refused to parse, and in the throttled
		// case actively makes things worse.
		if errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrTokenSuspended) ||
			errors.Is(err, ErrVerifyRequest) || errors.Is(err, ErrAuthThrottled) {
			return identity, err
		}
		// The inbound request was cancelled: retrying is pointless.
		if ctx.Err() != nil {
			return TokenIdentity{}, fmt.Errorf("verify aborted: %w: %w", ctx.Err(), ErrAuthService)
		}
		lastErr = err
	}

	if lastErr == nil {
		lastErr = ErrAuthService
	}
	return TokenIdentity{}, lastErr
}

// hashToken digests the plaintext token so that only the digest crosses the
// wire. Auth normalises case; we send lowercase hex.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (c *Client) verifyOnce(ctx context.Context, hash string) (TokenIdentity, error) {
	payload, err := json.Marshal(verifyRequest{Hash: hash})
	if err != nil {
		return TokenIdentity{}, fmt.Errorf("marshal verify request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.verifyURL, bytes.NewReader(payload))
	if err != nil {
		return TokenIdentity{}, fmt.Errorf("create verify request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// No Authorization header: verify needs no credential of its own, and the
	// plaintext token must not be forwarded. The hash in the body is the whole
	// request.

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TokenIdentity{}, fmt.Errorf("verify request failed: %w", ErrAuthService)
	}
	// Drain before closing so the connection returns to the idle pool instead
	// of being torn down; verify sits on every inbound request, so a fresh TCP
	// (and TLS) handshake per call is not affordable.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxVerifyBodyBytes))
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK:
		body, err := decodeVerifyResponse(resp.Body)
		if err != nil {
			return TokenIdentity{}, err
		}
		if strings.TrimSpace(body.ID) == "" {
			return TokenIdentity{}, fmt.Errorf("missing token identity: %w", ErrAuthService)
		}
		// A 200 always means usable per the contract. If auth ever says
		// otherwise, believe the flag and fail closed rather than serving a
		// request on a token that just told us it is not usable.
		if !body.Usable {
			return body.identity(), ErrTokenSuspended
		}
		return body.identity(), nil
	case http.StatusUnauthorized:
		return TokenIdentity{}, ErrInvalidToken
	case http.StatusForbidden:
		// The 403 body names the actor. If it fails to parse we still know the
		// outcome from the status; only the audit detail is lost.
		body, err := decodeVerifyResponse(resp.Body)
		if err != nil {
			return TokenIdentity{}, ErrTokenSuspended
		}
		return body.identity(), ErrTokenSuspended
	case http.StatusBadRequest:
		return TokenIdentity{}, fmt.Errorf("auth rejected verify request as malformed: %w", ErrVerifyRequest)
	case http.StatusTooManyRequests:
		if after := resp.Header.Get("Retry-After"); after != "" {
			return TokenIdentity{}, fmt.Errorf("retry after %s: %w", after, ErrAuthThrottled)
		}
		return TokenIdentity{}, ErrAuthThrottled
	default:
		return TokenIdentity{}, fmt.Errorf("verify service status %d: %w", resp.StatusCode, ErrAuthService)
	}
}

func decodeVerifyResponse(r io.Reader) (verifyResponse, error) {
	var body verifyResponse
	if err := json.NewDecoder(io.LimitReader(r, maxVerifyBodyBytes)).Decode(&body); err != nil {
		return verifyResponse{}, fmt.Errorf("decode verify response: %w", ErrAuthService)
	}
	return body, nil
}

// TokenFromContext returns the identity injected by VerifyMiddleware. ok is
// false when the request did not pass through the middleware.
func TokenFromContext(ctx context.Context) (TokenIdentity, bool) {
	identity, ok := ctx.Value(tokenContextKey).(TokenIdentity)
	return identity, ok
}

func bearerTokenFromHeader(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", errors.New("authorization header is required")
	}

	parts := strings.Fields(value)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", errors.New("invalid authorization header format")
	}

	return parts[1], nil
}
