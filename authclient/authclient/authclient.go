// Package authclient provides the shared authentication middleware used by
// every NoGraph business service.
//
// Tokens issued by the auth service are opaque (not JWTs) and cannot be
// verified locally, so each request is validated by calling the auth service's
// verify endpoint. No token state is cached or persisted here: auth remains the
// single source of truth.
//
// A verify failure is classified as either ErrInvalidToken (the caller's token
// is bad or revoked, answered with 401) or ErrAuthService (auth itself is
// unhealthy, answered with 503), so a struggling auth service is never
// mistaken for an unauthenticated user.
package authclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type contextKey string

const userContextKey contextKey = "authclient.user"

// maxVerifyBodyBytes caps how much of the verify response we are willing to
// read, so a misbehaving auth service cannot balloon a business service's heap.
const maxVerifyBodyBytes = 1 << 20

// maxRetryCount bounds the exponential backoff shift so the computed delay
// cannot overflow time.Duration.
const maxRetryCount = 16

var (
	// ErrInvalidToken means auth answered definitively: the token is bad or
	// revoked. Callers get 401 and the request is not retried.
	ErrInvalidToken = errors.New("invalid token")
	// ErrAuthService means auth could not give an answer (timeout, transport
	// failure, unexpected status or body). Callers get 503, never 401.
	ErrAuthService = errors.New("auth service unavailable")
)

// Config holds the injectable settings for a Client. Every field except
// VerifyURL is optional and falls back to a documented default.
type Config struct {
	// VerifyURL is the auth service's verify endpoint. Required.
	VerifyURL string
	// Timeout bounds a single verify attempt, not the whole retry sequence.
	// Worst-case added latency is roughly
	// Timeout*(RetryCount+1) + sum(RetryBackoff*2^n).
	// Defaults to 300ms.
	Timeout time.Duration
	// RetryCount is the number of retries after the first attempt. Retries
	// apply only to ErrAuthService failures; an invalid token is never
	// retried. Defaults to 0 and is clamped to maxRetryCount.
	RetryCount int
	// RetryBackoff is the delay before the first retry, doubled for each
	// subsequent one. Defaults to 50ms.
	RetryBackoff time.Duration
	// HTTPClient defaults to http.DefaultClient. Supply your own to tune
	// connection pooling or transport settings.
	HTTPClient *http.Client
}

// UserIdentity is the verified caller as reported by the auth service.
type UserIdentity struct {
	ID    string `json:"id"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
}

type verifyResponse struct {
	Valid   bool         `json:"valid"`
	Revoked bool         `json:"revoked"`
	Error   string       `json:"error"`
	User    UserIdentity `json:"user"`
}

type verifyRequest struct {
	Token string `json:"token"`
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
		timeout = 300 * time.Millisecond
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
// verifies it against auth, and injects the resulting UserIdentity into the
// request context for downstream handlers. Unauthenticated requests are
// answered with 401 and never reach next; an auth outage yields 503.
func (c *Client) VerifyMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := bearerTokenFromHeader(r.Header.Get("Authorization"))
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			ctx := r.Context()
			user, err := c.verifyWithRetry(ctx, token)
			if err == nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, userContextKey, user)))
				return
			}

			if errors.Is(err, ErrInvalidToken) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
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

func (c *Client) verifyWithRetry(ctx context.Context, token string) (UserIdentity, error) {
	var lastErr error
	for attempt := 0; attempt <= c.retryCount; attempt++ {
		if attempt > 0 {
			backoff := c.retryBackoff * time.Duration(1<<(attempt-1))
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return UserIdentity{}, fmt.Errorf("verify aborted: %w: %w", ctx.Err(), ErrAuthService)
			case <-timer.C:
			}
		}

		// Each attempt gets its own timeout budget. Sharing one deadline
		// across attempts makes retries useless in the case they exist for:
		// the first attempt burns the whole budget and every retry then
		// starts already expired.
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		user, err := c.verifyOnce(attemptCtx, token)
		cancel()

		if err == nil {
			return user, nil
		}
		if errors.Is(err, ErrInvalidToken) {
			return UserIdentity{}, err
		}
		// The inbound request was cancelled: retrying is pointless.
		if ctx.Err() != nil {
			return UserIdentity{}, fmt.Errorf("verify aborted: %w: %w", ctx.Err(), ErrAuthService)
		}
		lastErr = err
	}

	if lastErr == nil {
		lastErr = ErrAuthService
	}
	return UserIdentity{}, lastErr
}

func (c *Client) verifyOnce(ctx context.Context, token string) (UserIdentity, error) {
	payload, err := json.Marshal(verifyRequest{Token: token})
	if err != nil {
		return UserIdentity{}, fmt.Errorf("marshal verify request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.verifyURL, bytes.NewReader(payload))
	if err != nil {
		return UserIdentity{}, fmt.Errorf("create verify request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return UserIdentity{}, fmt.Errorf("verify request failed: %w", ErrAuthService)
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
		var body verifyResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxVerifyBodyBytes)).Decode(&body); err != nil {
			return UserIdentity{}, fmt.Errorf("decode verify response: %w", ErrAuthService)
		}
		if !body.Valid || body.Revoked {
			return UserIdentity{}, ErrInvalidToken
		}
		if strings.TrimSpace(body.User.ID) == "" {
			return UserIdentity{}, fmt.Errorf("missing user identity: %w", ErrAuthService)
		}
		return body.User, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return UserIdentity{}, ErrInvalidToken
	default:
		return UserIdentity{}, fmt.Errorf("verify service status %d: %w", resp.StatusCode, ErrAuthService)
	}
}

// UserFromContext returns the identity injected by VerifyMiddleware. ok is
// false when the request did not pass through the middleware.
func UserFromContext(ctx context.Context) (UserIdentity, bool) {
	user, ok := ctx.Value(userContextKey).(UserIdentity)
	return user, ok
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
