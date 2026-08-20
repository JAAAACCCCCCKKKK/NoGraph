package authclient

import (
	"net/http"
	"net/http/httptest"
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
