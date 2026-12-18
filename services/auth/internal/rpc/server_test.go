package rpc

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/auth"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/metrics"
	authv1 "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/pb/nograph/auth/v1"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// stubVerifier answers every hash the same way and records what it was asked.
type stubVerifier struct {
	result auth.VerifyResult
	err    error
	panics bool
	asked  string

	exists    bool
	existsErr error
	askedID   uuid.UUID
}

func (s *stubVerifier) TokenExists(_ context.Context, id uuid.UUID) (bool, error) {
	s.askedID = id
	return s.exists, s.existsErr
}

func (s *stubVerifier) VerifyHash(_ context.Context, hash string) (auth.VerifyResult, error) {
	if s.panics {
		panic("boom")
	}
	s.asked = hash
	return s.result, s.err
}

// dial serves NewServer(v) on an in-memory listener and returns a connection
// to it, so the test goes through real marshalling and real interceptors.
func dial(t *testing.T, v Verifier) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1 << 16)
	srv := NewServer(v)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestVerifyTokenReturnsTheActor(t *testing.T) {
	id := uuid.New()
	stub := &stubVerifier{result: auth.VerifyResult{ID: id, Usable: true, Permissions: []string{"tokens.revoke"}}}
	client := authv1.NewAuthServiceClient(dial(t, stub))

	resp, err := client.VerifyToken(context.Background(), &authv1.VerifyTokenRequest{Hash: "abc"})
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if resp.GetId() != id.String() || !resp.GetUsable() {
		t.Errorf("got id=%q usable=%v, want id=%q usable=true", resp.GetId(), resp.GetUsable(), id)
	}
	if got := resp.GetPermissions(); len(got) != 1 || got[0] != "tokens.revoke" {
		t.Errorf("permissions = %v, want [tokens.revoke]", got)
	}
	if stub.asked != "abc" {
		t.Errorf("verifier was asked about %q, want the hash from the request", stub.asked)
	}
}

// A suspended token is an answer, not an error: the caller needs the ID to
// record who it refused.
func TestVerifyTokenNamesAnUnusableToken(t *testing.T) {
	id := uuid.New()
	client := authv1.NewAuthServiceClient(dial(t, &stubVerifier{result: auth.VerifyResult{ID: id, Usable: false}}))

	resp, err := client.VerifyToken(context.Background(), &authv1.VerifyTokenRequest{Hash: "abc"})
	if err != nil {
		t.Fatalf("an unusable token must be an OK response, got %v", err)
	}
	if resp.GetUsable() || resp.GetId() != id.String() {
		t.Errorf("got id=%q usable=%v, want id=%q usable=false", resp.GetId(), resp.GetUsable(), id)
	}
}

func TestVerifyTokenStatusCodes(t *testing.T) {
	cases := []struct {
		name string
		stub *stubVerifier
		want codes.Code
	}{
		{"malformed hash", &stubVerifier{err: auth.ErrMalformedHash}, codes.InvalidArgument},
		{"unknown hash", &stubVerifier{err: auth.ErrNoSuchToken}, codes.NotFound},
		{"lookup failure", &stubVerifier{err: errors.New("dial tcp 10.0.0.5:5432: refused")}, codes.Internal},
		{"panic", &stubVerifier{panics: true}, codes.Internal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Counted with the status the caller got, a panic's included.
			counter := metrics.GRPCServerHandled.WithLabelValues(authv1.AuthService_VerifyToken_FullMethodName, tc.want.String())
			before := testutil.ToFloat64(counter)

			client := authv1.NewAuthServiceClient(dial(t, tc.stub))
			_, err := client.VerifyToken(context.Background(), &authv1.VerifyTokenRequest{Hash: "abc"})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %s, want %s (err: %v)", got, tc.want, err)
			}
			if got := testutil.ToFloat64(counter) - before; got != 1 {
				t.Errorf("counted %v times as %s, want 1", got, tc.want)
			}
			// An internal cause names hosts and ports; none of it may reach
			// the caller.
			if tc.stub.err != nil && tc.want == codes.Internal && status.Convert(err).Message() == tc.stub.err.Error() {
				t.Errorf("internal error leaked its cause: %q", status.Convert(err).Message())
			}
		})
	}
}

func TestHealthReportsServing(t *testing.T) {
	client := healthpb.NewHealthClient(dial(t, &stubVerifier{}))

	resp, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{
		Service: authv1.AuthService_ServiceDesc.ServiceName,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("status = %s, want SERVING", resp.GetStatus())
	}
}

func TestTokenExistsAnswersForTheID(t *testing.T) {
	for _, exists := range []bool{true, false} {
		id := uuid.New()
		stub := &stubVerifier{exists: exists}
		client := authv1.NewAuthServiceClient(dial(t, stub))

		resp, err := client.TokenExists(context.Background(), &authv1.TokenExistsRequest{Id: id.String()})
		if err != nil {
			t.Fatalf("TokenExists: %v", err)
		}
		if resp.GetExists() != exists {
			t.Errorf("exists = %v, want %v", resp.GetExists(), exists)
		}
		if stub.askedID != id {
			t.Errorf("verifier was asked about %s, want %s", stub.askedID, id)
		}
	}
}

func TestTokenExistsRefusesWhatIsNotAnID(t *testing.T) {
	client := authv1.NewAuthServiceClient(dial(t, &stubVerifier{}))
	_, err := client.TokenExists(context.Background(), &authv1.TokenExistsRequest{Id: "not-a-uuid"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %s, want InvalidArgument", status.Code(err))
	}
}

// The cause names hosts and queries: it is logged, and the caller learns only
// that there was no answer.
func TestTokenExistsHidesALookupFailure(t *testing.T) {
	client := authv1.NewAuthServiceClient(dial(t, &stubVerifier{existsErr: errors.New("dial tcp 10.0.0.5:5432: refused")}))
	_, err := client.TokenExists(context.Background(), &authv1.TokenExistsRequest{Id: uuid.NewString()})
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %s, want Internal", status.Code(err))
	}
	if msg := status.Convert(err).Message(); msg != "could not look up token" {
		t.Errorf("message = %q leaks or differs", msg)
	}
}
