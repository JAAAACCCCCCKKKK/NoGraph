package authclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type contextKey string

const userContextKey contextKey = "authclient.user"

var (
	ErrInvalidToken = errors.New("invalid token")
	ErrAuthService  = errors.New("auth service unavailable")
)

type Config struct {
	VerifyURL    string
	Timeout      time.Duration
	RetryCount   int
	RetryBackoff time.Duration
	HTTPClient   *http.Client
}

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

type Client struct {
	verifyURL    string
	timeout      time.Duration
	retryCount   int
	retryBackoff time.Duration
	httpClient   *http.Client
}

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
		retryCount:   max(0, cfg.RetryCount),
		retryBackoff: retryBackoff,
		httpClient:   httpClient,
	}, nil
}

func MustVerifyMiddleware(cfg Config) func(http.Handler) http.Handler {
	mw, err := VerifyMiddleware(cfg)
	if err != nil {
		panic(err)
	}
	return mw
}

func VerifyMiddleware(cfg Config) (func(http.Handler) http.Handler, error) {
	client, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return client.VerifyMiddleware(), nil
}

func (c *Client) VerifyMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := bearerTokenFromHeader(r.Header.Get("Authorization"))
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			ctx, cancel := context.WithTimeout(r.Context(), c.timeout)
			defer cancel()

			user, err := c.verifyWithRetry(ctx, token)
			if err == nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey, user)))
				return
			}

			if errors.Is(err, ErrInvalidToken) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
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
				return UserIdentity{}, fmt.Errorf("verify timeout: %w", ErrAuthService)
			case <-timer.C:
			}
		}

		user, err := c.verifyOnce(ctx, token)
		if err == nil {
			return user, nil
		}
		if errors.Is(err, ErrInvalidToken) {
			return UserIdentity{}, err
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
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var body verifyResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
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
	if parts[1] == "" {
		return "", errors.New("empty token")
	}

	return parts[1], nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
