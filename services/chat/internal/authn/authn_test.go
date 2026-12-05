package authn

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/auth/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stubAuth is an AuthServiceClient that replays a script of answers, one per
// call, repeating the last.
type stubAuth struct {
	answers []answer
	calls   int
	hashes  []string

	lookups     []lookup
	lookupCalls int
	ids         []string
}

type answer struct {
	resp *authv1.VerifyTokenResponse
	err  error
}

func (s *stubAuth) VerifyToken(_ context.Context, req *authv1.VerifyTokenRequest, _ ...grpc.CallOption) (*authv1.VerifyTokenResponse, error) {
	a := s.answers[min(s.calls, len(s.answers)-1)]
	s.calls++
	s.hashes = append(s.hashes, req.GetHash())
	return a.resp, a.err
}

// TokenExists replays its own script the same way.
func (s *stubAuth) TokenExists(_ context.Context, req *authv1.TokenExistsRequest, _ ...grpc.CallOption) (*authv1.TokenExistsResponse, error) {
	a := s.lookups[min(s.lookupCalls, len(s.lookups)-1)]
	s.lookupCalls++
	s.ids = append(s.ids, req.GetId())
	return a.resp, a.err
}

type lookup struct {
	resp *authv1.TokenExistsResponse
	err  error
}

func live(id uuid.UUID, perms ...string) answer {
	return answer{resp: &authv1.VerifyTokenResponse{Id: id.String(), Usable: true, Permissions: perms}}
}

func fails(code codes.Code) answer {
	return answer{err: status.Error(code, "nope")}
}

func fastClient(stub *stubAuth, retries int) *Client {
	return New(stub, Config{Timeout: time.Second, RetryCount: retries, RetryBackoff: time.Millisecond})
}

func TestVerifySendsTheHashNeverTheToken(t *testing.T) {
	id := uuid.New()
	stub := &stubAuth{answers: []answer{live(id, "chat.moderate")}}

	identity, err := fastClient(stub, 0).Verify(context.Background(), "ngp_secret")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if identity.ID != id || !identity.Can("chat.moderate") || identity.Can("forum.moderate") {
		t.Errorf("identity = %+v", identity)
	}
	if got := stub.hashes[0]; got != HashToken("ngp_secret") || got == "ngp_secret" {
		t.Errorf("sent %q; want the SHA-256 digest of the token", got)
	}
}

func TestVerifyClassifiesOutcomes(t *testing.T) {
	id := uuid.New()
	cases := []struct {
		name      string
		answer    answer
		want      error
		wantCalls int
		namesID   bool
	}{
		{"unknown token", fails(codes.NotFound), ErrInvalidToken, 1, false},
		{"suspended token", answer{resp: &authv1.VerifyTokenResponse{Id: id.String(), Usable: false}}, ErrTokenSuspended, 1, true},
		{"malformed request", fails(codes.InvalidArgument), ErrVerifyRequest, 1, false},
		{"auth down", fails(codes.Unavailable), ErrAuthService, 3, false},
		{"auth broken", fails(codes.Internal), ErrAuthService, 3, false},
		{"unparsable id", answer{resp: &authv1.VerifyTokenResponse{Id: "nope", Usable: true}}, ErrAuthService, 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAuth{answers: []answer{tc.answer}}
			identity, err := fastClient(stub, 2).Verify(context.Background(), "ngp_x")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			// Definitive answers are not retried; only "could not say" is.
			if stub.calls != tc.wantCalls {
				t.Errorf("auth was called %d times, want %d", stub.calls, tc.wantCalls)
			}
			if tc.namesID != (identity.ID == id) {
				t.Errorf("identity = %+v, namesID want %v", identity, tc.namesID)
			}
		})
	}
}

func TestVerifyRecoversOnRetry(t *testing.T) {
	id := uuid.New()
	stub := &stubAuth{answers: []answer{fails(codes.Unavailable), live(id)}}

	identity, err := fastClient(stub, 1).Verify(context.Background(), "ngp_x")
	if err != nil || identity.ID != id {
		t.Fatalf("identity = %+v, err = %v; want a recovery on the second attempt", identity, err)
	}
}

func TestRequireMapsFailuresToStatus(t *testing.T) {
	id := uuid.New()
	cases := []struct {
		name   string
		header string
		answer answer
		want   int
	}{
		{"no header", "", live(id), http.StatusUnauthorized},
		{"not bearer", "Basic abc", live(id), http.StatusUnauthorized},
		{"unknown token", "Bearer ngp_x", fails(codes.NotFound), http.StatusUnauthorized},
		{"suspended", "Bearer ngp_x", answer{resp: &authv1.VerifyTokenResponse{Id: id.String()}}, http.StatusForbidden},
		// The one that matters most: an outage is a 503, never a 401.
		{"auth down", "Bearer ngp_x", fails(codes.Unavailable), http.StatusServiceUnavailable},
		{"live", "Bearer ngp_x", live(id), http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAuth{answers: []answer{tc.answer}}
			var seen Identity
			handler := Require(fastClient(stub, 0))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen, _ = FromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusOK && seen.ID != id {
				t.Errorf("handler saw identity %+v, want %s", seen, id)
			}
			if tc.want != http.StatusOK && seen.ID != uuid.Nil {
				t.Error("handler ran for a refused request")
			}
		})
	}
}

func TestTokenExistsAsksAuthByID(t *testing.T) {
	for _, exists := range []bool{true, false} {
		id := uuid.New()
		stub := &stubAuth{lookups: []lookup{{resp: &authv1.TokenExistsResponse{Exists: exists}}}}

		got, err := fastClient(stub, 2).TokenExists(context.Background(), id)
		if err != nil {
			t.Fatalf("TokenExists: %v", err)
		}
		if got != exists || stub.lookupCalls != 1 || stub.ids[0] != id.String() {
			t.Errorf("exists=%v after %d calls with %v; want %v after 1 call with %s",
				got, stub.lookupCalls, stub.ids, exists, id)
		}
	}
}

// Like verifying: an outage is retried and then reported as one, never as
// "nobody"; a request auth could not parse is this package's bug, not retried.
func TestTokenExistsClassifiesFailures(t *testing.T) {
	cases := []struct {
		name      string
		code      codes.Code
		want      error
		wantCalls int
	}{
		{"auth down", codes.Unavailable, ErrAuthService, 3},
		{"malformed request", codes.InvalidArgument, ErrVerifyRequest, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAuth{lookups: []lookup{{err: status.Error(tc.code, "nope")}}}
			exists, err := fastClient(stub, 2).TokenExists(context.Background(), uuid.New())
			if !errors.Is(err, tc.want) || exists {
				t.Errorf("got (%v, %v), want (false, %v)", exists, err, tc.want)
			}
			if stub.lookupCalls != tc.wantCalls {
				t.Errorf("%d calls, want %d", stub.lookupCalls, tc.wantCalls)
			}
		})
	}
}

func TestTokenExistsStopsWhenTheCallerLeaves(t *testing.T) {
	stub := &stubAuth{lookups: []lookup{{err: status.Error(codes.Unavailable, "nope")}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := New(stub, Config{RetryCount: 3, RetryBackoff: time.Hour}).TokenExists(ctx, uuid.New())
	if !errors.Is(err, ErrAuthService) || !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want a cancelled ErrAuthService", err)
	}
	if stub.lookupCalls != 1 {
		t.Errorf("%d calls, want 1: nobody is waiting for a retry", stub.lookupCalls)
	}
}
