package authclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifyMiddlewareSuccess(t *testing.T) {
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"user":{"id":"u-1","email":"u@example.com"}}`))
	}))
	defer verifyServer.Close()

	mw, err := VerifyMiddleware(Config{VerifyURL: verifyServer.URL})
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := UserFromContext(r.Context())
		if !ok {
			t.Fatalf("UserFromContext() not found")
		}
		if user.ID != "u-1" {
			t.Fatalf("unexpected user ID: %s", user.ID)
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+"test-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestVerifyMiddlewareInvalidToken(t *testing.T) {
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer verifyServer.Close()

	mw, err := VerifyMiddleware(Config{VerifyURL: verifyServer.URL})
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}

	calledNext := false
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calledNext = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+"test-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
	if calledNext {
		t.Fatal("next handler should not be called")
	}
}

func TestVerifyMiddlewareRetriesOnTransientFailure(t *testing.T) {
	var calls int32
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"user":{"id":"u-2"}}`))
	}))
	defer verifyServer.Close()

	mw, err := VerifyMiddleware(Config{
		VerifyURL:    verifyServer.URL,
		RetryCount:   1,
		RetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+"test-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("verify calls = %d, want 2", got)
	}
}

func TestVerifyMiddlewareRejectsBadAuthorizationHeader(t *testing.T) {
	mw, err := VerifyMiddleware(Config{VerifyURL: "http://127.0.0.1/verify"})
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
}

// stall blocks until the caller gives up or the cap elapses, whichever comes
// first, so a test server handler never outlives the test that started it.
func stall(r *http.Request, limit time.Duration) {
	select {
	case <-r.Context().Done():
	case <-time.After(limit):
	}
}

func newTestRequest(auth string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	return req
}

func serve(t *testing.T, cfg Config, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	mw, err := VerifyMiddleware(cfg)
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}
	nextCalled := false
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr, nextCalled
}

// A timing-out auth service must still be retried: the timeout budget is
// per-attempt, so a retry does not inherit an already-expired deadline.
func TestVerifyMiddlewareRetriesOnTimeout(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		stall(r, 500*time.Millisecond)
	}))
	defer srv.Close()

	rr, next := serve(t, Config{
		VerifyURL:    srv.URL,
		Timeout:      50 * time.Millisecond,
		RetryCount:   2,
		RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer test-token"))

	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("verify attempts = %d, want 3", got)
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if next {
		t.Error("next handler should not be called")
	}
}

// A single slow attempt followed by a healthy one must be rescued by the retry.
func TestVerifyMiddlewareRetryRescuesTransientStall(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			stall(r, 500*time.Millisecond)
			return
		}
		_, _ = w.Write([]byte(`{"valid":true,"user":{"id":"u-1"}}`))
	}))
	defer srv.Close()

	rr, next := serve(t, Config{
		VerifyURL:    srv.URL,
		Timeout:      50 * time.Millisecond,
		RetryCount:   1,
		RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer test-token"))

	if rr.Code != http.StatusOK || !next {
		t.Errorf("status = %d, next = %v; want 200 and next called", rr.Code, next)
	}
}

// An invalid token is a terminal answer, not a transient failure: no retry.
func TestVerifyMiddlewareDoesNotRetryInvalidToken(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	rr, _ := serve(t, Config{
		VerifyURL: srv.URL, RetryCount: 3, RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer test-token"))

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1", got)
	}
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
}

func TestVerifyMiddlewareResponseSemantics(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"valid token", http.StatusOK, `{"valid":true,"user":{"id":"u-1"}}`, http.StatusOK},
		{"valid false", http.StatusOK, `{"valid":false}`, http.StatusUnauthorized},
		{"revoked", http.StatusOK, `{"valid":true,"revoked":true,"user":{"id":"u"}}`, http.StatusUnauthorized},
		{"blank user id", http.StatusOK, `{"valid":true,"user":{"id":"  "}}`, http.StatusServiceUnavailable},
		{"malformed json", http.StatusOK, `not-json`, http.StatusServiceUnavailable},
		{"empty body", http.StatusOK, ``, http.StatusServiceUnavailable},
		{"forbidden", http.StatusForbidden, ``, http.StatusUnauthorized},
		{"auth 500", http.StatusInternalServerError, ``, http.StatusServiceUnavailable},
		{"auth 502", http.StatusBadGateway, ``, http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			rr, next := serve(t, Config{VerifyURL: srv.URL}, newTestRequest("Bearer test-token"))
			if rr.Code != tc.want {
				t.Errorf("status = %d, want %d", rr.Code, tc.want)
			}
			if next != (tc.want == http.StatusOK) {
				t.Errorf("next called = %v, want %v", next, tc.want == http.StatusOK)
			}
		})
	}
}

func TestVerifyMiddlewareAuthorizationHeader(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"blank", "   ", http.StatusUnauthorized},
		{"scheme only", "Bearer", http.StatusUnauthorized},
		{"wrong scheme", "Basic dXNlcjpwYXNz", http.StatusUnauthorized},
		{"token only", "test-token", http.StatusUnauthorized},
		{"too many parts", "Bearer a b", http.StatusUnauthorized},
		{"lowercase scheme", "bearer test-token", http.StatusOK},
		{"extra whitespace", "Bearer    test-token", http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var reached int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&reached, 1)
				_, _ = w.Write([]byte(`{"valid":true,"user":{"id":"u-1"}}`))
			}))
			defer srv.Close()

			rr, _ := serve(t, Config{VerifyURL: srv.URL}, newTestRequest(tc.header))
			if rr.Code != tc.want {
				t.Errorf("status = %d, want %d", rr.Code, tc.want)
			}
			// A malformed header must be rejected locally, without burning an
			// auth round trip.
			if tc.want != http.StatusOK && atomic.LoadInt32(&reached) != 0 {
				t.Errorf("auth service called %d times, want 0", reached)
			}
		})
	}
}

// The verify call sits on every inbound request; connections must be reused.
func TestVerifyReusesConnections(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		conns[r.RemoteAddr] = true
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()

	c, err := New(Config{VerifyURL: srv.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := c.verifyOnce(context.Background(), "test-token"); err == nil {
			t.Fatal("verifyOnce() error = nil, want error")
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(conns) != 1 {
		t.Errorf("distinct connections = %d, want 1 (response body not drained?)", len(conns))
	}
}

// If the caller hangs up mid-verify there is nobody to answer: do not retry
// and do not report a fabricated status.
func TestVerifyMiddlewareClientCancellation(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		stall(r, 500*time.Millisecond)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	mw := MustVerifyMiddleware(Config{
		VerifyURL: srv.URL, Timeout: time.Second, RetryCount: 3, RetryBackoff: time.Millisecond,
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called")
	}))

	time.AfterFunc(30*time.Millisecond, cancel)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, newTestRequest("Bearer test-token").WithContext(ctx))

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1 (no retry after cancellation)", got)
	}
	if rr.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rr.Body.String())
	}
}

func TestErrorClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"invalid", http.StatusOK, `{"valid":false}`, ErrInvalidToken},
		{"unauthorized", http.StatusUnauthorized, ``, ErrInvalidToken},
		{"server error", http.StatusInternalServerError, ``, ErrAuthService},
		{"garbage", http.StatusOK, `{`, ErrAuthService},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := New(Config{VerifyURL: srv.URL})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			_, err = c.verifyWithRetry(context.Background(), "test-token")
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

func TestNewConfigDefaultsAndValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Error("New() with empty VerifyURL: error = nil, want error")
	}
	if _, err := New(Config{VerifyURL: "   "}); err == nil {
		t.Error("New() with blank VerifyURL: error = nil, want error")
	}

	c, err := New(Config{VerifyURL: "http://auth.internal/verify", RetryCount: -5})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if c.timeout != 300*time.Millisecond {
		t.Errorf("timeout = %v, want 300ms", c.timeout)
	}
	if c.retryBackoff != 50*time.Millisecond {
		t.Errorf("retryBackoff = %v, want 50ms", c.retryBackoff)
	}
	if c.retryCount != 0 {
		t.Errorf("retryCount = %d, want 0 (negative clamped)", c.retryCount)
	}
	if c.httpClient == nil {
		t.Error("httpClient = nil, want default")
	}

	c, err = New(Config{VerifyURL: "http://auth.internal/verify", RetryCount: 1 << 20})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if c.retryCount != maxRetryCount {
		t.Errorf("retryCount = %d, want %d (clamped)", c.retryCount, maxRetryCount)
	}
}

func TestUserFromContextAbsent(t *testing.T) {
	if _, ok := UserFromContext(context.Background()); ok {
		t.Error("UserFromContext() ok = true, want false")
	}
}
