package authn

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/auth/v1"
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

// TokenExists completes the interface; the forum never asks it.
func (s *stubAuth) TokenExists(context.Context, *authv1.TokenExistsRequest, ...grpc.CallOption) (*authv1.TokenExistsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "the forum does not ask this")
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
	stub := &stubAuth{answers: []answer{live(id, "forum.moderate")}}

	identity, err := fastClient(stub, 0).Verify(context.Background(), "ngp_secret")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if identity.ID != id || !identity.Can("forum.moderate") || identity.Can("chat.moderate") {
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
