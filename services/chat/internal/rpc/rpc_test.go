package rpc

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/inbox"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/metrics"
	chatv1 "github.com/JAAAACCCCCCKKKK/nograph-chat/internal/pb/nograph/chat/v1"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/presence"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/realtime"
	"github.com/JAAAACCCCCCKKKK/nograph-chat/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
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

// backend is the Redis-backed half of a ChatService: a hub and a presence
// tracker over one in-memory Redis.
func backend(t *testing.T) (*realtime.Hub, *presence.Tracker, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	return realtime.NewHub(rdb, "test:rpc"), presence.New(rdb), mr
}

// serve runs a ChatService on an in-memory listener and returns a connection
// presenting clientSecret, built the way a real peer builds one.
func serve(t *testing.T, store *inbox.Store, tracker *presence.Tracker, serverSecret, clientSecret string) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1 << 16)
	srv := NewChatServer(store, tracker, serverSecret)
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

func badRequest() *chatv1.GetPresenceRequest {
	return &chatv1.GetPresenceRequest{ActorIds: []string{"not-a-uuid"}}
}

// Notify can put text on a person's screen, so the secret is the difference
// between an internal RPC and an open one. It is checked before the handler
// runs: a refused call is UNAUTHENTICATED, an admitted one is judged on its
// argument.
func TestSharedSecret(t *testing.T) {
	cases := []struct {
		name                       string
		serverSecret, clientSecret string
		want                       codes.Code
	}{
		{"right secret", "s3cret", "s3cret", codes.InvalidArgument},
		{"wrong secret", "s3cret", "guess", codes.Unauthenticated},
		{"prefix of the secret", "s3cret", "s3c", codes.Unauthenticated},
		{"no secret presented", "s3cret", "", codes.Unauthenticated},
		{"check disabled", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := chatv1.NewChatServiceClient(serve(t, nil, nil, tc.serverSecret, tc.clientSecret))
			_, err := client.GetPresence(context.Background(), badRequest())
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %s, want %s", got, tc.want)
			}
		})
	}
}

// A probe holds no secret, and must not need one.
func TestHealthNeedsNoSecret(t *testing.T) {
	client := healthpb.NewHealthClient(serve(t, nil, nil, "s3cret", ""))
	resp, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{
		Service: chatv1.ChatService_ServiceDesc.ServiceName,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("status = %s, want SERVING", resp.GetStatus())
	}
}

// Dial is how a real peer connects: over TCP, presenting the secret on every
// call.
func TestDialPresentsTheSecret(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	srv := NewChatServer(nil, nil, "s3cret")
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
		_, err = chatv1.NewChatServiceClient(conn).GetPresence(ctx, badRequest())
		return status.Code(err)
	}

	getPresence := chatv1.ChatService_GetPresence_FullMethodName
	served := func(code codes.Code) float64 {
		return testutil.ToFloat64(metrics.GRPCServerHandled.WithLabelValues(getPresence, code.String()))
	}
	made := func(code codes.Code) float64 {
		return testutil.ToFloat64(metrics.GRPCClientHandled.WithLabelValues(getPresence, code.String()))
	}
	servedBefore := map[codes.Code]float64{codes.InvalidArgument: served(codes.InvalidArgument), codes.Unauthenticated: served(codes.Unauthenticated)}
	madeBefore := map[codes.Code]float64{codes.InvalidArgument: made(codes.InvalidArgument), codes.Unauthenticated: made(codes.Unauthenticated)}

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
	_, err = chatv1.NewChatServiceClient(conn).GetPresence(ctx, &chatv1.GetPresenceRequest{})
	if got := status.Code(err); got != codes.Unavailable && got != codes.DeadlineExceeded {
		t.Errorf("a call to a dead peer: code = %s, want UNAVAILABLE", got)
	}
}

// A handler that panics costs that one call an INTERNAL, not the process -
// and the next call is served as if nothing happened.
func TestPanicInAHandlerIsContained(t *testing.T) {
	// A nil presence tracker makes the handler dereference nil once it gets
	// past argument validation.
	client := chatv1.NewChatServiceClient(serve(t, nil, nil, "", ""))
	ctx := context.Background()

	internal := metrics.GRPCServerHandled.WithLabelValues(chatv1.ChatService_GetPresence_FullMethodName, codes.Internal.String())
	before := testutil.ToFloat64(internal)

	_, err := client.GetPresence(ctx, &chatv1.GetPresenceRequest{ActorIds: []string{uuid.NewString()}})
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

	if _, err := client.GetPresence(ctx, badRequest()); status.Code(err) != codes.InvalidArgument {
		t.Errorf("the server did not survive the panic: next call returned %v", err)
	}
}

func TestGetPresence(t *testing.T) {
	_, tracker, _ := backend(t)
	client := chatv1.NewChatServiceClient(serve(t, nil, tracker, "", ""))
	ctx := context.Background()

	online, offline := uuid.New(), uuid.New()
	if _, err := tracker.Touch(ctx, online, "conn-1"); err != nil {
		t.Fatalf("Touch: %v", err)
	}

	// Asked about the same actor twice, the answer names them once.
	resp, err := client.GetPresence(ctx, &chatv1.GetPresenceRequest{
		ActorIds: []string{offline.String(), online.String(), online.String()},
	})
	if err != nil {
		t.Fatalf("GetPresence: %v", err)
	}
	if got := resp.GetOnlineActorIds(); len(got) != 1 || got[0] != online.String() {
		t.Errorf("online = %v, want only %s", got, online)
	}

	if resp, err := client.GetPresence(ctx, &chatv1.GetPresenceRequest{}); err != nil || len(resp.GetOnlineActorIds()) != 0 {
		t.Errorf("empty request: %v, %v; want an empty answer", resp, err)
	}
	if _, err := client.GetPresence(ctx, &chatv1.GetPresenceRequest{ActorIds: make([]string, maxBatch+1)}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("oversized batch: code = %s, want INVALID_ARGUMENT", status.Code(err))
	}
}

func TestNotifyValidation(t *testing.T) {
	hub, tracker, _ := backend(t)
	// No database: a notification that is refused, or tells nobody, never
	// reaches one.
	client := chatv1.NewChatServiceClient(serve(t, inbox.New(nil, hub), tracker, "", ""))
	ctx := context.Background()
	someone := []string{uuid.NewString()}
	long := func(n int) string { return string(make([]byte, n)) }

	for name, req := range map[string]*chatv1.NotifyRequest{
		"no notification": {ActorIds: someone},
		"no kind":         {ActorIds: someone, Notification: &chatv1.Notification{Title: "t"}},
		"no title":        {ActorIds: someone, Notification: &chatv1.Notification{Kind: "k"}},
		"kind too long":   {ActorIds: someone, Notification: &chatv1.Notification{Kind: long(65), Title: "t"}},
		"title too long":  {ActorIds: someone, Notification: &chatv1.Notification{Kind: "k", Title: long(201)}},
		"body too long":   {ActorIds: someone, Notification: &chatv1.Notification{Kind: "k", Title: "t", Body: long(501)}},
		"link too long":   {ActorIds: someone, Notification: &chatv1.Notification{Kind: "k", Title: "t", Link: long(501)}},
		"bad actor id":    {ActorIds: []string{"nope"}, Notification: &chatv1.Notification{Kind: "k", Title: "t"}},
	} {
		if _, err := client.Notify(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: code = %s, want INVALID_ARGUMENT", name, status.Code(err))
		}
	}

	// Nobody to tell is a success that told nobody, not an error.
	resp, err := client.Notify(ctx, &chatv1.NotifyRequest{Notification: &chatv1.Notification{Kind: "k", Title: "t"}})
	if err != nil || resp.GetOnlineRecipients() != 0 {
		t.Errorf("no recipients: %v, %v", resp, err)
	}
}

// With Redis gone presence cannot be read, and GetPresence says UNAVAILABLE -
// a caller should treat that as "try later", which is what it is.
func TestRedisOutageIsUnavailable(t *testing.T) {
	_, tracker, mr := backend(t)
	client := chatv1.NewChatServiceClient(serve(t, nil, tracker, "", ""))
	mr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.GetPresence(ctx, &chatv1.GetPresenceRequest{ActorIds: []string{uuid.NewString()}}); status.Code(err) != codes.Unavailable {
		t.Errorf("GetPresence: code = %s, want UNAVAILABLE", status.Code(err))
	}
}

// Notify stores before it pushes, so it is the database it cannot do
// without. Redis being gone costs only the live push and the online count;
// the database being gone is UNAVAILABLE.
func TestNotifyStoresInTheInbox(t *testing.T) {
	db := testdb.New(t)
	hub, tracker, mr := backend(t)
	store := inbox.New(db, hub)
	client := chatv1.NewChatServiceClient(serve(t, store, tracker, "", ""))
	ctx := context.Background()

	alice, bob := uuid.New(), uuid.New()
	if _, err := tracker.Touch(ctx, alice, "conn-1"); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	notify := func(recipients ...uuid.UUID) (*chatv1.NotifyResponse, error) {
		ids := make([]string, 0, len(recipients))
		for _, r := range recipients {
			ids = append(ids, r.String())
		}
		return client.Notify(ctx, &chatv1.NotifyRequest{
			ActorIds:     ids,
			Notification: &chatv1.Notification{Kind: "forum.reply", Title: "Bob replied", Link: "/threads/1"},
		})
	}
	inboxOf := func(actor uuid.UUID) []inbox.Entry {
		t.Helper()
		page, err := store.List(ctx, actor, false, 0, 50)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return page.Entries
	}

	resp, err := notify(alice, bob)
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if resp.GetOnlineRecipients() != 1 {
		t.Errorf("online recipients = %d, want 1", resp.GetOnlineRecipients())
	}
	for _, actor := range []uuid.UUID{alice, bob} {
		if got := inboxOf(actor); len(got) != 1 || got[0].Title != "Bob replied" {
			t.Errorf("inbox of %s = %+v, want the notification once", actor, got)
		}
	}

	mr.Close()
	if resp, err := notify(alice); err != nil || resp.GetOnlineRecipients() != 0 {
		t.Errorf("with Redis gone: %v, %v; want stored, with no online count", resp, err)
	}
	if got := inboxOf(alice); len(got) != 2 {
		t.Errorf("with Redis gone the inbox holds %d, want 2: it does not need Redis", len(got))
	}

	downStore := inbox.New(closedDB(t), hub)
	downClient := chatv1.NewChatServiceClient(serve(t, downStore, tracker, "", ""))
	_, err = downClient.Notify(ctx, &chatv1.NotifyRequest{
		ActorIds: []string{alice.String()}, Notification: &chatv1.Notification{Kind: "k", Title: "t"},
	})
	if status.Code(err) != codes.Unavailable {
		t.Errorf("with the database gone: code = %s, want UNAVAILABLE", status.Code(err))
	}
}

// closedDB is a connection to the test database whose pool is already
// closed: every query on it fails, as it would with the database down.
func closedDB(t *testing.T) *gorm.DB {
	t.Helper()
	testdb.New(t) // skips without a test database, and loads its DSN
	db, err := gorm.Open(postgres.Open(os.Getenv(testdb.EnvVar)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("accessing pool: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("closing pool: %v", err)
	}
	return db
}
