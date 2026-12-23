package gossiper

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// deadlineProbe is a server interceptor recording how much time the last
// call had left when it arrived.
type deadlineProbe struct {
	mu   sync.Mutex
	left time.Duration
	had  bool
}

func (p *deadlineProbe) interceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		d, ok := ctx.Deadline()
		p.mu.Lock()
		p.left, p.had = time.Until(d), ok
		p.mu.Unlock()
		return handler(ctx, req)
	}
}

func (p *deadlineProbe) last() (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.left, p.had
}

func serveBufconn(t *testing.T, interceptors ...grpc.UnaryServerInterceptor) ClientOption {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv, health := NewGRPCServer(interceptors...)
	health.SetServingStatus("", healthgrpc.HealthCheckResponse_SERVING)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return WithDialOptions(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
}

func TestNewClient_AppliesRegisteredInterceptorsAndDefaultDeadline(t *testing.T) {
	saved := transport.ClientUnaryInterceptors()
	t.Cleanup(func() { transport.ResetClientUnaryInterceptorsForTest(saved) })
	transport.ResetClientUnaryInterceptorsForTest(nil)
	RegisterClientUnaryInterceptor(ServiceAuthClientInterceptor("abc"))

	probe := &deadlineProbe{}
	dialer := serveBufconn(t, ServiceAuthServerInterceptor("abc"), probe.interceptor())

	var order []string
	mark := func(name string) grpc.UnaryClientInterceptor {
		return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			order = append(order, name)
			return invoker(ctx, method, req, reply, cc, opts...)
		}
	}

	client, conn, err := NewClient("passthrough:///bufnet", healthgrpc.NewHealthClient, dialer, WithUnaryInterceptors(mark("extra"), nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	resp, err := client.Check(context.Background(), &healthgrpc.HealthCheckRequest{})
	if err != nil || resp.GetStatus() != healthgrpc.HealthCheckResponse_SERVING {
		t.Fatalf("the registered service-auth token must go out, got %v %v", resp, err)
	}
	if len(order) != 1 || order[0] != "extra" {
		t.Fatalf("WithUnaryInterceptors must run, got %v", order)
	}
	if left, had := probe.last(); !had || left > DefaultCallTimeout || left < DefaultCallTimeout-2*time.Second {
		t.Fatalf("a call without a deadline must get DefaultCallTimeout, got had=%v left=%v", had, left)
	}
}

func TestNewClient_OptionsChangeTheDefaults(t *testing.T) {
	saved := transport.ClientUnaryInterceptors()
	t.Cleanup(func() { transport.ResetClientUnaryInterceptorsForTest(saved) })
	transport.ResetClientUnaryInterceptorsForTest(nil)
	RegisterClientUnaryInterceptor(ServiceAuthClientInterceptor("abc"))

	probe := &deadlineProbe{}
	dialer := serveBufconn(t, ServiceAuthServerInterceptor("abc"), probe.interceptor())

	client, conn, err := NewClient("passthrough:///bufnet", healthgrpc.NewHealthClient, dialer, WithCallTimeout(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := client.Check(context.Background(), &healthgrpc.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if left, _ := probe.last(); left > 3*time.Second || left < time.Second {
		t.Fatalf("WithCallTimeout must set the default deadline, got %v", left)
	}

	bare, bareConn, err := NewClient("passthrough:///bufnet", healthgrpc.NewHealthClient, dialer, WithoutRegisteredInterceptors(), WithRetryPolicy(StrictRetryPolicy()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bareConn.Close() })
	if _, err := bare.Check(context.Background(), &healthgrpc.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("WithoutRegisteredInterceptors must leave the token out, got %v", err)
	}
}

func TestNewClient_NeedsAConstructor(t *testing.T) {
	var ctor func(grpc.ClientConnInterface) healthgrpc.HealthClient
	if _, _, err := NewClient("passthrough:///bufnet", ctor); err == nil {
		t.Fatal("a nil constructor must be an error")
	}
}

func TestClientDialOptions_ForPools(t *testing.T) {
	opts := ClientDialOptions(WithCallTimeout(time.Second), nil)
	if len(opts) != 4 {
		t.Fatalf("credentials, tracing, keepalive and the chain expected, got %d options", len(opts))
	}
	if got := len(ClientDialOptions(WithDialOptions(grpc.WithUserAgent("x")))); got != 5 {
		t.Fatalf("WithDialOptions must append, got %d options", got)
	}
}
