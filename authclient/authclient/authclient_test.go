package authclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testToken and testTokenHash are a plaintext token and its SHA-256 digest.
// The hash is what must appear on the wire; the plaintext must not.
const (
	testToken     = "ngp_test-token"
	testTokenHash = "bb20eb6ca5661569242c952512a528072c7592141470a14ecefd7398747d1143"
)

// okBody is a well-formed 200 from POST /auth/verify.
const okBody = `{"id":"tok-1","usable":true,"permissions":[]}`

// The contract test: this package must send {"hash": "<hex sha256>"} and must
// never forward the plaintext token, in the body or in a header. Getting this
// wrong is invisible to a mock that echoes back whatever it is asked, which is
// exactly how the previous invented contract passed its own test suite.
func TestVerifyRequestSendsOnlyTheHash(t *testing.T) {
	type captured struct {
		body    []byte
		auth    string
		ctype   string
		method  string
		hasAuth bool
	}
	var got captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.body, _ = io.ReadAll(r.Body)
		got.auth = r.Header.Get("Authorization")
		_, got.hasAuth = r.Header["Authorization"]
		got.ctype = r.Header.Get("Content-Type")
		got.method = r.Method
		_, _ = w.Write([]byte(okBody))
	}))
	defer srv.Close()

	c, err := New(Config{VerifyURL: srv.URL})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := c.Verify(context.Background(), testToken); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}

	if got.method != http.MethodPost {
		t.Errorf("method = %s, want POST", got.method)
	}
	if got.ctype != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.ctype)
	}
	if got.hasAuth {
		t.Errorf("Authorization header sent (%q); the plaintext token must stop at this boundary", got.auth)
	}

	var sent map[string]any
	if err := json.Unmarshal(got.body, &sent); err != nil {
		t.Fatalf("request body is not JSON: %v (%s)", err, got.body)
	}
	if _, ok := sent["token"]; ok {
		t.Errorf("request body carries a %q field; auth expects %q and the plaintext must never be forwarded", "token", "hash")
	}
	hash, ok := sent["hash"].(string)
	if !ok {
		t.Fatalf(`request body has no string "hash" field: %s`, got.body)
	}
	if hash != hashToken(testToken) {
		t.Errorf("hash = %q, want %q", hash, hashToken(testToken))
	}
	if hash != testTokenHash {
		t.Errorf("hash = %q, want the SHA-256 of %q (%s)", hash, testToken, testTokenHash)
	}
}

func TestVerifyMiddlewareSuccess(t *testing.T) {
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"tok-1","usable":true,"permissions":["tokens.revoke"]}`))
	}))
	defer verifyServer.Close()

	mw, err := VerifyMiddleware(Config{VerifyURL: verifyServer.URL})
	if err != nil {
		t.Fatalf("VerifyMiddleware() error = %v", err)
	}

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := TokenFromContext(r.Context())
		if !ok {
			t.Fatalf("TokenFromContext() not found")
		}
		if identity.ID != "tok-1" {
			t.Fatalf("unexpected token ID: %s", identity.ID)
		}
		if !identity.HasPermission("tokens.revoke") {
			t.Errorf("HasPermission(tokens.revoke) = false, want true")
		}
		if identity.HasPermission("tokens.immune") {
			t.Errorf("HasPermission(tokens.immune) = true, want false")
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestVerifyMiddlewareInvalidToken(t *testing.T) {
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"no token matches this hash"}`))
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
	req.Header.Set("Authorization", "Bearer "+testToken)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
	if got := rr.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want %q", got, "Bearer")
	}
	if calledNext {
		t.Fatal("next handler should not be called")
	}
}

// A suspended or revoked token is a real token on hold. Refuse it, but say so:
// collapsing it into 401 tells a moderated user they are unknown, which they
// cannot act on.
func TestVerifyMiddlewareSuspendedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"id":"tok-held","usable":false,"permissions":[]}`))
	}))
	defer srv.Close()

	rr, next := serve(t, Config{VerifyURL: srv.URL}, newTestRequest("Bearer "+testToken))
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusForbidden)
	}
	if next {
		t.Error("next handler should not be called")
	}

	// The 403 body names the actor so a refusing service can log who it
	// turned away.
	c, err := New(Config{VerifyURL: srv.URL})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	identity, err := c.Verify(context.Background(), testToken)
	if !errors.Is(err, ErrTokenSuspended) {
		t.Fatalf("error = %v, want ErrTokenSuspended", err)
	}
	if identity.ID != "tok-held" {
		t.Errorf("identity.ID = %q, want %q (403 must still name the actor)", identity.ID, "tok-held")
	}
}

// A 400 means this package built a request auth would not parse. That is our
// bug, not the caller's: report 500, and do not retry something that will be
// refused identically every time.
func TestVerifyMiddlewareMalformedRequestIsOurBug(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"hash must be a hex-encoded SHA-256 digest of the token"}`))
	}))
	defer srv.Close()

	rr, next := serve(t, Config{
		VerifyURL: srv.URL, RetryCount: 3, RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer "+testToken))

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1 (a malformed request is not transient)", got)
	}
	if next {
		t.Error("next handler should not be called")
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
		_, _ = w.Write([]byte(okBody))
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
	req.Header.Set("Authorization", "Bearer "+testToken)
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
	mw, err := VerifyMiddleware(Config{VerifyURL: "http://127.0.0.1/auth/verify"})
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
	}, newTestRequest("Bearer "+testToken))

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
		_, _ = w.Write([]byte(okBody))
	}))
	defer srv.Close()

	rr, next := serve(t, Config{
		VerifyURL:    srv.URL,
		Timeout:      50 * time.Millisecond,
		RetryCount:   1,
		RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer "+testToken))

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
	}, newTestRequest("Bearer "+testToken))

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1", got)
	}
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
}

// Retrying a throttle spends the very budget it is waiting on. Refuse once,
// as a 503, and let the pressure off auth.
func TestVerifyMiddlewareDoesNotRetryThrottling(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	rr, next := serve(t, Config{
		VerifyURL: srv.URL, RetryCount: 3, RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer "+testToken))

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1 (retrying a throttle worsens it)", got)
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if next {
		t.Error("next handler should not be called")
	}
}

// A suspended token is terminal too: auth already gave its answer.
func TestVerifyMiddlewareDoesNotRetrySuspendedToken(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"id":"tok-held","usable":false,"permissions":[]}`))
	}))
	defer srv.Close()

	rr, _ := serve(t, Config{
		VerifyURL: srv.URL, RetryCount: 3, RetryBackoff: time.Millisecond,
	}, newTestRequest("Bearer "+testToken))

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("verify attempts = %d, want 1", got)
	}
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rr.Code, http.StatusForbidden)
	}
}

func TestVerifyMiddlewareResponseSemantics(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"usable token", http.StatusOK, okBody, http.StatusOK},
		{"200 but not usable", http.StatusOK, `{"id":"tok-1","usable":false}`, http.StatusForbidden},
		{"blank token id", http.StatusOK, `{"id":"  ","usable":true}`, http.StatusServiceUnavailable},
		{"missing token id", http.StatusOK, `{"usable":true}`, http.StatusServiceUnavailable},
		{"malformed json", http.StatusOK, `not-json`, http.StatusServiceUnavailable},
		{"empty body", http.StatusOK, ``, http.StatusServiceUnavailable},
		{"unknown hash", http.StatusUnauthorized, `{"error":"no token matches this hash"}`, http.StatusUnauthorized},
		{"suspended", http.StatusForbidden, `{"id":"t","usable":false,"permissions":[]}`, http.StatusForbidden},
		{"suspended, unparsable body", http.StatusForbidden, ``, http.StatusForbidden},
		{"bad request", http.StatusBadRequest, `{"error":"invalid request body"}`, http.StatusInternalServerError},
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

			rr, next := serve(t, Config{VerifyURL: srv.URL}, newTestRequest("Bearer "+testToken))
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
		{"token only", testToken, http.StatusUnauthorized},
		{"too many parts", "Bearer a b", http.StatusUnauthorized},
		{"lowercase scheme", "bearer " + testToken, http.StatusOK},
		{"extra whitespace", "Bearer    " + testToken, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var reached int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&reached, 1)
				_, _ = w.Write([]byte(okBody))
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
		if _, err := c.verifyOnce(context.Background(), testTokenHash); err == nil {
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
	h.ServeHTTP(rr, newTestRequest("Bearer "+testToken).WithContext(ctx))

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
		{"unknown hash", http.StatusUnauthorized, `{"error":"no token matches this hash"}`, ErrInvalidToken},
		{"suspended", http.StatusForbidden, `{"id":"t","usable":false}`, ErrTokenSuspended},
		{"200 not usable", http.StatusOK, `{"id":"t","usable":false}`, ErrTokenSuspended},
		{"malformed request", http.StatusBadRequest, `{"error":"invalid request body"}`, ErrVerifyRequest},
		{"throttled", http.StatusTooManyRequests, ``, ErrAuthThrottled},
		{"throttled is an auth failure", http.StatusTooManyRequests, ``, ErrAuthService},
		{"server error", http.StatusInternalServerError, ``, ErrAuthService},
		{"garbage", http.StatusOK, `{`, ErrAuthService},
		{"missing id", http.StatusOK, `{"usable":true}`, ErrAuthService},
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
			_, err = c.Verify(context.Background(), testToken)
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

	c, err := New(Config{VerifyURL: "http://auth.internal/auth/verify", RetryCount: -5})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if c.timeout != 500*time.Millisecond {
		t.Errorf("timeout = %v, want 500ms", c.timeout)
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

	c, err = New(Config{VerifyURL: "http://auth.internal/auth/verify", RetryCount: 1 << 20})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if c.retryCount != maxRetryCount {
		t.Errorf("retryCount = %d, want %d (clamped)", c.retryCount, maxRetryCount)
	}
}

func TestTokenFromContextAbsent(t *testing.T) {
	if _, ok := TokenFromContext(context.Background()); ok {
		t.Error("TokenFromContext() ok = true, want false")
	}
}

func TestHasPermission(t *testing.T) {
	identity := TokenIdentity{ID: "tok-1", Permissions: []string{"tokens.revoke"}}
	if !identity.HasPermission("tokens.revoke") {
		t.Error("HasPermission(tokens.revoke) = false, want true")
	}
	if identity.HasPermission("tokens.immune") {
		t.Error("HasPermission(tokens.immune) = true, want false")
	}
	// An ordinary token carries no permissions and is not a lesser token.
	if (TokenIdentity{ID: "tok-2"}).HasPermission("tokens.revoke") {
		t.Error("empty permissions: HasPermission = true, want false")
	}
}
