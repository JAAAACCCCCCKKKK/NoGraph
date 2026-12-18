package rpc

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/metrics"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/models"
	forumv1 "github.com/JAAAACCCCCCKKKK/nograph-forum/internal/pb/nograph/forum/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-forum/internal/testdb"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// serve runs a ForumService on an in-memory listener and returns a connection
// presenting clientSecret, built the way a real peer builds one.
func serve(t *testing.T, db *gorm.DB, serverSecret, clientSecret string) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1 << 16)
	srv := NewForumServer(db, serverSecret)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	opts := []grpc.DialOption{
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	if clientSecret != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(secretCredentials{secret: clientSecret}))
	}
	conn, err := grpc.NewClient("passthrough:///bufnet", opts...)
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The secret is checked before the handler runs, so these need no database:
// a refused call never reaches it, and an admitted one fails on its argument.
func TestSharedSecret(t *testing.T) {
	cases := []struct {
		name                       string
		serverSecret, clientSecret string
		want                       codes.Code
	}{
		{"right secret", "s3cret", "s3cret", codes.InvalidArgument},
		{"wrong secret", "s3cret", "guess", codes.Unauthenticated},
		{"no secret presented", "s3cret", "", codes.Unauthenticated},
		{"check disabled", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := forumv1.NewForumServiceClient(serve(t, nil, tc.serverSecret, tc.clientSecret))
			_, err := client.GetThread(context.Background(), &forumv1.GetThreadRequest{Id: "not-a-uuid"})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %s, want %s", got, tc.want)
			}
		})
	}
}

// A probe holds no secret, and must not need one.
func TestHealthNeedsNoSecret(t *testing.T) {
	client := healthpb.NewHealthClient(serve(t, nil, "s3cret", ""))
	resp, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{
		Service: forumv1.ForumService_ServiceDesc.ServiceName,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("status = %s, want SERVING", resp.GetStatus())
	}
}

func TestGetThread(t *testing.T) {
	db := testdb.New(t)
	client := forumv1.NewForumServiceClient(serve(t, db, "", ""))
	ctx := context.Background()

	author := uuid.New()
	board := models.Board{Slug: "general", Name: "General", CreatedBy: author}
	if err := db.Create(&board).Error; err != nil {
		t.Fatalf("seeding board: %v", err)
	}
	thread := models.Thread{BoardID: board.ID, AuthorID: author, Title: "Hello", Locked: true}
	if err := db.Create(&thread).Error; err != nil {
		t.Fatalf("seeding thread: %v", err)
	}

	resp, err := client.GetThread(ctx, &forumv1.GetThreadRequest{Id: thread.ID.String()})
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	got := resp.GetThread()
	if got.GetTitle() != "Hello" || got.GetBoardSlug() != "general" || got.GetAuthorId() != author.String() || !got.GetLocked() {
		t.Errorf("thread = %+v", got)
	}

	if _, err := client.GetThread(ctx, &forumv1.GetThreadRequest{Id: uuid.NewString()}); status.Code(err) != codes.NotFound {
		t.Errorf("unknown thread: code = %s, want NOT_FOUND", status.Code(err))
	}

	// A deleted thread is gone to other services exactly as it is to REST.
	if err := db.Model(&thread).Update("deleted_at", time.Now()).Error; err != nil {
		t.Fatalf("deleting thread: %v", err)
	}
	if _, err := client.GetThread(ctx, &forumv1.GetThreadRequest{Id: thread.ID.String()}); status.Code(err) != codes.NotFound {
		t.Errorf("deleted thread: code = %s, want NOT_FOUND", status.Code(err))
	}
}

func TestGetProfiles(t *testing.T) {
	db := testdb.New(t)
	client := forumv1.NewForumServiceClient(serve(t, db, "", ""))
	ctx := context.Background()

	alice, bob, nobody := uuid.New(), uuid.New(), uuid.New()
	for id, name := range map[uuid.UUID]string{alice: "Alice", bob: "Bob"} {
		if err := db.Create(&models.Profile{ActorID: id, DisplayName: name}).Error; err != nil {
			t.Fatalf("seeding profile: %v", err)
		}
	}

	resp, err := client.GetProfiles(ctx, &forumv1.GetProfilesRequest{
		ActorIds: []string{alice.String(), nobody.String(), bob.String()},
	})
	if err != nil {
		t.Fatalf("GetProfiles: %v", err)
	}
	names := map[string]string{}
	for _, p := range resp.GetProfiles() {
		names[p.GetActorId()] = p.GetDisplayName()
	}
	// An actor with no profile is absent, not an error.
	if len(names) != 2 || names[alice.String()] != "Alice" || names[bob.String()] != "Bob" {
		t.Errorf("profiles = %v", names)
	}

	if resp, err := client.GetProfiles(ctx, &forumv1.GetProfilesRequest{}); err != nil || len(resp.GetProfiles()) != 0 {
		t.Errorf("empty request: %v, %v; want an empty answer", resp, err)
	}
	if _, err := client.GetProfiles(ctx, &forumv1.GetProfilesRequest{ActorIds: []string{"nope"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("malformed id: code = %s, want INVALID_ARGUMENT", status.Code(err))
	}
	if _, err := client.GetProfiles(ctx, &forumv1.GetProfilesRequest{ActorIds: make([]string, maxBatch+1)}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("oversized batch: code = %s, want INVALID_ARGUMENT", status.Code(err))
	}
}

// Dial is how a real peer connects: over TCP, presenting the secret on every
// call. This goes through it end to end rather than through a hand-built
// connection.
func TestDialPresentsTheSecret(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	srv := NewForumServer(nil, "s3cret")
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	call := func(secret string) codes.Code {
		conn, err := Dial(lis.Addr().String(), secret)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = forumv1.NewForumServiceClient(conn).GetThread(ctx, &forumv1.GetThreadRequest{Id: "not-a-uuid"})
		return status.Code(err)
	}

	getThread := forumv1.ForumService_GetThread_FullMethodName
	served := func(code codes.Code) float64 {
		return testutil.ToFloat64(metrics.GRPCServerHandled.WithLabelValues(getThread, code.String()))
	}
	made := func(code codes.Code) float64 {
		return testutil.ToFloat64(metrics.GRPCClientHandled.WithLabelValues(getThread, code.String()))
	}
	servedBefore := map[codes.Code]float64{codes.InvalidArgument: served(codes.InvalidArgument), codes.Unauthenticated: served(codes.Unauthenticated)}
	madeBefore := map[codes.Code]float64{codes.InvalidArgument: made(codes.InvalidArgument), codes.Unauthenticated: made(codes.Unauthenticated)}

	// INVALID_ARGUMENT means the call got past the secret and was judged on
	// its argument.
	if got := call("s3cret"); got != codes.InvalidArgument {
		t.Errorf("with the secret: code = %s, want INVALID_ARGUMENT", got)
	}
	if got := call("wrong"); got != codes.Unauthenticated {
		t.Errorf("with the wrong secret: code = %s, want UNAUTHENTICATED", got)
	}
	if got := call(""); got != codes.Unauthenticated {
		t.Errorf("with no secret: code = %s, want UNAUTHENTICATED", got)
	}

	// Both ends count every call, refused ones included, under the code it
	// ended with.
	for code, want := range map[codes.Code]float64{codes.InvalidArgument: 1, codes.Unauthenticated: 2} {
		if got := served(code) - servedBefore[code]; got != want {
			t.Errorf("server counted %v calls ending %s, want %v", got, code, want)
		}
		if got := made(code) - madeBefore[code]; got != want {
			t.Errorf("client counted %v calls ending %s, want %v", got, code, want)
		}
	}
}

// Dialling does not connect, so a peer that is down is not a startup failure:
// it surfaces as UNAVAILABLE on the call that needed it.
func TestDialIsLazy(t *testing.T) {
	conn, err := Dial("127.0.0.1:1", "s3cret")
	if err != nil {
		t.Fatalf("Dial to a dead address failed at dial time: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = forumv1.NewForumServiceClient(conn).GetProfiles(ctx, &forumv1.GetProfilesRequest{})
	if got := status.Code(err); got != codes.Unavailable && got != codes.DeadlineExceeded {
		t.Errorf("a call to a dead peer: code = %s, want UNAVAILABLE", got)
	}
}

// A handler that panics costs that one call an INTERNAL, not the process -
// and the next call is served as if nothing happened.
func TestPanicInAHandlerIsContained(t *testing.T) {
	// A nil database makes the handler dereference nil once it gets past
	// argument validation.
	client := forumv1.NewForumServiceClient(serve(t, nil, "", ""))
	ctx := context.Background()

	internal := metrics.GRPCServerHandled.WithLabelValues(forumv1.ForumService_GetThread_FullMethodName, codes.Internal.String())
	before := testutil.ToFloat64(internal)

	_, err := client.GetThread(ctx, &forumv1.GetThreadRequest{Id: uuid.NewString()})
	if got := status.Code(err); got != codes.Internal {
		t.Fatalf("code = %s, want INTERNAL", got)
	}
	// Counted with the status the caller was given, though it panicked.
	if got := testutil.ToFloat64(internal) - before; got != 1 {
		t.Errorf("a panicking call was counted %v times as INTERNAL, want 1", got)
	}
	if msg := status.Convert(err).Message(); msg != "internal error" {
		t.Errorf("message = %q; a panic must not describe itself to the caller", msg)
	}

	if _, err := client.GetThread(ctx, &forumv1.GetThreadRequest{Id: "not-a-uuid"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("the server did not survive the panic: next call returned %v", err)
	}
}

func TestGetThreadRejectsAMalformedID(t *testing.T) {
	client := forumv1.NewForumServiceClient(serve(t, nil, "", ""))
	for _, id := range []string{"", "nope", "123"} {
		if _, err := client.GetThread(context.Background(), &forumv1.GetThreadRequest{Id: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("id %q: code = %s, want INVALID_ARGUMENT", id, status.Code(err))
		}
	}
}

// With the database gone both RPCs answer INTERNAL, and say nothing about why.
func TestDatabaseOutageIsInternal(t *testing.T) {
	testdb.New(t) // skips without a test database, and loads its DSN
	broken, err := gorm.Open(postgres.Open(os.Getenv(testdb.EnvVar)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	sqlDB, _ := broken.DB()
	_ = sqlDB.Close()

	client := forumv1.NewForumServiceClient(serve(t, broken, "", ""))
	ctx := context.Background()

	_, err = client.GetThread(ctx, &forumv1.GetThreadRequest{Id: uuid.NewString()})
	if status.Code(err) != codes.Internal || strings.Contains(status.Convert(err).Message(), "sql") {
		t.Errorf("GetThread: %v, want an opaque INTERNAL", err)
	}
	_, err = client.GetProfiles(ctx, &forumv1.GetProfilesRequest{ActorIds: []string{uuid.NewString()}})
	if status.Code(err) != codes.Internal || strings.Contains(status.Convert(err).Message(), "sql") {
		t.Errorf("GetProfiles: %v, want an opaque INTERNAL", err)
	}
}
