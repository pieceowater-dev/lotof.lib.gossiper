package gossiper

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// dialTestServer serves `server` over an in-memory listener and returns a
// health client connected to it.
func dialTestServer(t *testing.T, server *grpc.Server) healthgrpc.HealthClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return healthgrpc.NewHealthClient(conn)
}

func TestNewGRPCServer_HealthStartsNotServing(t *testing.T) {
	server, healthServer := NewGRPCServer()
	client := dialTestServer(t, server)

	resp, err := client.Check(context.Background(), &healthgrpc.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health check: %v", err)
	}
	if resp.GetStatus() != healthgrpc.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health must start NOT_SERVING, got %v", resp.GetStatus())
	}

	healthServer.SetServingStatus("", healthgrpc.HealthCheckResponse_SERVING)
	resp, err = client.Check(context.Background(), &healthgrpc.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health check: %v", err)
	}
	if resp.GetStatus() != healthgrpc.HealthCheckResponse_SERVING {
		t.Fatalf("health must follow SetServingStatus, got %v", resp.GetStatus())
	}
}

func TestNewGRPCServer_InterceptorOrder(t *testing.T) {
	var calls []string
	record := func(name string) grpc.UnaryServerInterceptor {
		return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			calls = append(calls, name)
			return handler(ctx, req)
		}
	}
	server, _ := NewGRPCServer(record("first"), record("second"))
	client := dialTestServer(t, server)

	if _, err := client.Check(context.Background(), &healthgrpc.HealthCheckRequest{}); err != nil {
		t.Fatalf("health check: %v", err)
	}
	if len(calls) != 2 || calls[0] != "first" || calls[1] != "second" {
		t.Fatalf("interceptors must run in the given order, got %v", calls)
	}
}

func TestNewGRPCServer_RecoversPanicsFromInterceptors(t *testing.T) {
	panicking := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		panic("boom")
	}
	server, _ := NewGRPCServer(panicking)
	client := dialTestServer(t, server)

	_, err := client.Check(context.Background(), &healthgrpc.HealthCheckRequest{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("a panic in the chain must surface as codes.Internal, got %v", err)
	}
}

func TestNewGRPCServer_RegistersHealthButNotReflectionByDefault(t *testing.T) {
	t.Setenv(GRPCReflectionEnv, "")
	server, _ := NewGRPCServer()
	info := server.GetServiceInfo()
	if _, ok := info["grpc.health.v1.Health"]; !ok {
		t.Fatalf("expected health service, got %v", info)
	}
	if _, ok := info["grpc.reflection.v1.ServerReflection"]; ok {
		t.Fatalf("reflection must be off by default, got %v", info)
	}
}

func TestNewGRPCServer_ReflectionOnWithFlag(t *testing.T) {
	t.Setenv(GRPCReflectionEnv, "true")
	server, _ := NewGRPCServer()
	if _, ok := server.GetServiceInfo()["grpc.reflection.v1.ServerReflection"]; !ok {
		t.Fatal("reflection expected with GRPC_REFLECTION_ENABLED=true")
	}
}

// streamerDesc is a hand-written streaming service for the stream-chain
// tests: Echo answers every message with the same message until the client
// closes its side; Boom panics.
var streamerDesc = grpc.ServiceDesc{
	ServiceName: "gossiper.test.Streamer",
	HandlerType: (*any)(nil),
	Streams: []grpc.StreamDesc{
		{
			StreamName:    "Echo",
			ServerStreams: true,
			ClientStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				for {
					var m wrapperspb.StringValue
					if err := stream.RecvMsg(&m); err != nil {
						if errors.Is(err, io.EOF) {
							return nil
						}
						return err
					}
					if err := stream.SendMsg(&m); err != nil {
						return err
					}
				}
			},
		},
		{
			StreamName:    "Boom",
			ServerStreams: true,
			Handler: func(any, grpc.ServerStream) error {
				panic("boom")
			},
		},
	},
}

// dialStreamer serves `server` with the test streaming service registered
// and returns a connection to it.
func dialStreamer(t *testing.T, server *grpc.Server) *grpc.ClientConn {
	t.Helper()
	server.RegisterService(&streamerDesc, struct{}{})
	lis := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// echoOnce opens Echo, sends one message and returns the reply's error.
func echoOnce(ctx context.Context, conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cs, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/gossiper.test.Streamer/Echo")
	if err != nil {
		return err
	}
	if err := cs.SendMsg(wrapperspb.String("ping")); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	_ = cs.CloseSend()
	var got wrapperspb.StringValue
	if err := cs.RecvMsg(&got); err != nil {
		return err
	}
	if got.GetValue() != "ping" {
		return status.Errorf(codes.DataLoss, "echo returned %q", got.GetValue())
	}
	return nil
}

func TestNewGRPCServer_RefusesUnguardedStreams(t *testing.T) {
	server, _ := NewGRPCServer(ServiceAuthServerInterceptor("topsecret"))
	conn := dialStreamer(t, server)

	ctx := metadata.AppendToOutgoingContext(context.Background(), ServiceAuthMetadataKey, "topsecret")
	if err := echoOnce(ctx, conn); status.Code(err) != codes.Unimplemented {
		t.Fatalf("a stream the unary interceptors cannot check must be refused, got %v", err)
	}
}

func TestNewGRPCServer_HealthWatchStaysOpen(t *testing.T) {
	server, _ := NewGRPCServer(ServiceAuthServerInterceptor("topsecret", "/grpc.health.v1.Health/"))
	client := dialTestServer(t, server)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	watch, err := client.Watch(ctx, &healthgrpc.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health watch: %v", err)
	}
	resp, err := watch.Recv()
	if err != nil {
		t.Fatalf("health watch must stay open, got %v", err)
	}
	if resp.GetStatus() != healthgrpc.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health must start NOT_SERVING, got %v", resp.GetStatus())
	}
}

func TestNewGRPCServerWithConfig_ServiceAuthGuardsUnaryAndStreams(t *testing.T) {
	auth, err := NewServiceAuth("topsecret", ServiceAuthEnforce)
	if err != nil {
		t.Fatalf("NewServiceAuth: %v", err)
	}
	server, _ := NewGRPCServerWithConfig(GRPCServerConfig{ServiceAuth: auth})
	conn := dialStreamer(t, server)
	health := healthgrpc.NewHealthClient(conn)

	if err := echoOnce(context.Background(), conn); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a stream without a token must be refused, got %v", err)
	}
	wrong := metadata.AppendToOutgoingContext(context.Background(), ServiceAuthMetadataKey, "wrong")
	if err := echoOnce(wrong, conn); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a stream with a wrong token must be refused, got %v", err)
	}
	if _, err := health.Check(context.Background(), &healthgrpc.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a unary call without a token must be refused by the same check, got %v", err)
	}

	ok := metadata.AppendToOutgoingContext(context.Background(), ServiceAuthMetadataKey, "topsecret")
	if err := echoOnce(ok, conn); err != nil {
		t.Fatalf("a stream with the token must pass, got %v", err)
	}
	if _, err := health.Check(ok, &healthgrpc.HealthCheckRequest{}); err != nil {
		t.Fatalf("a unary call with the token must pass, got %v", err)
	}
}

func TestNewGRPCServerWithConfig_ExemptAndReportMode(t *testing.T) {
	auth, err := NewServiceAuth("topsecret", ServiceAuthReport, "/gossiper.test.Streamer/")
	if err != nil {
		t.Fatalf("NewServiceAuth: %v", err)
	}
	server, _ := NewGRPCServerWithConfig(GRPCServerConfig{ServiceAuth: auth})
	conn := dialStreamer(t, server)
	if err := echoOnce(context.Background(), conn); err != nil {
		t.Fatalf("an exempt stream must pass without a token, got %v", err)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	report, err := NewServiceAuth("topsecret", ServiceAuthReport)
	if err != nil {
		t.Fatalf("NewServiceAuth: %v", err)
	}
	server2, _ := NewGRPCServerWithConfig(GRPCServerConfig{ServiceAuth: report})
	conn2 := dialStreamer(t, server2)
	if err := echoOnce(context.Background(), conn2); err != nil {
		t.Fatalf("report mode must let a stream without a token through, got %v", err)
	}
	if !strings.Contains(buf.String(), "report mode") || !strings.Contains(buf.String(), "Streamer/Echo") {
		t.Fatalf("report mode must log the stream, got %q", buf.String())
	}
}

func TestNewGRPCServerWithConfig_OwnStreamInterceptorsOpenStreams(t *testing.T) {
	var seen []string
	server, _ := NewGRPCServerWithConfig(GRPCServerConfig{Stream: []grpc.StreamServerInterceptor{
		func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			seen = append(seen, info.FullMethod)
			return handler(srv, ss)
		},
	}})
	conn := dialStreamer(t, server)
	if err := echoOnce(context.Background(), conn); err != nil {
		t.Fatalf("a server with its own stream interceptors serves streams, got %v", err)
	}
	if len(seen) != 1 || seen[0] != "/gossiper.test.Streamer/Echo" {
		t.Fatalf("the stream interceptor must run, got %v", seen)
	}
}

func TestNewGRPCServerWithConfig_RecoversStreamPanics(t *testing.T) {
	auth, err := NewServiceAuth("topsecret", ServiceAuthEnforce)
	if err != nil {
		t.Fatalf("NewServiceAuth: %v", err)
	}
	server, _ := NewGRPCServerWithConfig(GRPCServerConfig{ServiceAuth: auth})
	conn := dialStreamer(t, server)

	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), ServiceAuthMetadataKey, "topsecret"), 5*time.Second)
	defer cancel()
	cs, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/gossiper.test.Streamer/Boom")
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	_ = cs.CloseSend()
	if err := cs.RecvMsg(&wrapperspb.StringValue{}); status.Code(err) != codes.Internal {
		t.Fatalf("a panic in a stream handler must end the stream with codes.Internal, got %v", err)
	}
}

func TestServiceAuth_NilRefusesEverything(t *testing.T) {
	var auth *ServiceAuth
	_, err := auth.Unary()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/x.Y/Z"}, func(context.Context, any) (any, error) { return nil, nil })
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a nil ServiceAuth must refuse, got %v", err)
	}
}

func TestSecretsEqual(t *testing.T) {
	cases := []struct {
		got, want string
		eq        bool
	}{
		{"topsecret", "topsecret", true},
		{"topsecreT", "topsecret", false},
		{"topsecret ", "topsecret", false},
		{"", "topsecret", false},
		{"", "", true},
	}
	for _, c := range cases {
		if secretsEqual(c.got, c.want) != c.eq {
			t.Errorf("secretsEqual(%q, %q) = %v, want %v", c.got, c.want, !c.eq, c.eq)
		}
	}
}
