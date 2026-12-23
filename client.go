package gossiper

import (
	"fmt"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/transport"
)

// DefaultCallTimeout is the deadline a call gets when its context has none:
// on Transport.Send, and on every connection made with ClientDialOptions,
// NewClientConn or NewClient (WithCallTimeout changes it per connection).
// Connections from the older CreateClient and WithClientInterceptors keep
// 60s (transport.DefaultCallDeadline) until the services have moved off them.
const DefaultCallTimeout = transport.DefaultCallTimeout

// RetryPolicy decides which calls are repeated after codes.Unavailable; see
// DefaultRetryPolicy, StrictRetryPolicy and WithRetryPolicy.
type RetryPolicy = transport.RetryPolicy

// DefaultRetryPolicy repeats read-named methods (Get…, List…, Find…, …) and
// methods marked NO_SIDE_EFFECTS or IDEMPOTENT in their proto, except a few
// read-named ones that change something on every call (DefaultRetryDeny). It
// is what every connection has always had.
func DefaultRetryPolicy() RetryPolicy { return transport.DefaultRetryPolicy() }

// StrictRetryPolicy ignores method names: only methods marked in proto
// (`option idempotency_level = NO_SIDE_EFFECTS;` or IDEMPOTENT), listed in
// RetryPolicy.Allow, or called with RetryOnUnavailable are repeated.
func StrictRetryPolicy() RetryPolicy { return transport.StrictRetryPolicy() }

// DefaultRetryDeny lists the read-named methods the built-in policies never
// repeat.
func DefaultRetryDeny() []string { return transport.DefaultRetryDeny() }

// NoRetry is a call option: this call is never repeated, whatever the
// connection's retry policy.
func NoRetry() grpc.CallOption { return transport.NoRetry() }

// RetryOnUnavailable is a call option: the caller vouches that the call is
// safe to repeat, so it is retried after codes.Unavailable even when the
// policy would not.
func RetryOnUnavailable() grpc.CallOption { return transport.RetryOnUnavailable() }

// ClientOption configures ClientDialOptions, NewClientConn and NewClient.
type ClientOption func(*clientOptions)

type clientOptions struct {
	unary          []grpc.UnaryClientInterceptor
	timeout        time.Duration
	retry          RetryPolicy
	retrySet       bool
	skipRegistered bool
	dial           []grpc.DialOption
}

// WithUnaryInterceptors adds interceptors after the registered ones and
// before the platform deadline and retry.
func WithUnaryInterceptors(interceptors ...grpc.UnaryClientInterceptor) ClientOption {
	return func(o *clientOptions) {
		for _, i := range interceptors {
			if i != nil {
				o.unary = append(o.unary, i)
			}
		}
	}
}

// WithCallTimeout sets the deadline for calls on this connection whose
// context has none (DefaultCallTimeout otherwise). Long operations are better
// off with an explicit deadline on the call's context.
func WithCallTimeout(d time.Duration) ClientOption {
	return func(o *clientOptions) { o.timeout = d }
}

// WithRetryPolicy sets which calls are repeated after codes.Unavailable
// (DefaultRetryPolicy otherwise).
func WithRetryPolicy(p RetryPolicy) ClientOption {
	return func(o *clientOptions) { o.retry, o.retrySet = p, true }
}

// WithoutRegisteredInterceptors leaves out the interceptors registered with
// RegisterClientUnaryInterceptor (the service-auth token among them).
func WithoutRegisteredInterceptors() ClientOption {
	return func(o *clientOptions) { o.skipRegistered = true }
}

// WithDialOptions appends grpc dial options after the platform ones; a later
// option of the same kind (transport credentials, for example) wins.
func WithDialOptions(opts ...grpc.DialOption) ClientOption {
	return func(o *clientOptions) { o.dial = append(o.dial, opts...) }
}

// ClientDialOptions are the dial options of a platform connection: plaintext
// inside the cluster, OTel trace propagation, keepalive (ClientKeepalive),
// and the unary chain -- the interceptors registered with
// RegisterClientUnaryInterceptor, then WithUnaryInterceptors, then a default
// deadline (DefaultCallTimeout or WithCallTimeout) and retries
// (DefaultRetryPolicy or WithRetryPolicy). Use them where the connection is
// dialled elsewhere, e.g. grpcpool.NewPooledClient(addr, gossiper.ClientDialOptions()...).
// Register interceptors first, dial after.
func ClientDialOptions(opts ...ClientOption) []grpc.DialOption {
	o := clientOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !o.retrySet {
		o.retry = transport.DefaultRetryPolicy()
	}
	var chain []grpc.UnaryClientInterceptor
	if !o.skipRegistered {
		chain = append(chain, transport.ClientUnaryInterceptors()...)
	}
	chain = append(chain, o.unary...)
	chain = append(chain, transport.ClientInterceptors(o.timeout, o.retry)...)

	dial := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		transport.ClientKeepalive(),
		grpc.WithChainUnaryInterceptor(chain...),
	}
	return append(dial, o.dial...)
}

// NewClientConn dials addr with ClientDialOptions. The connection is lazy:
// nothing is sent until the first call. Close it when done.
func NewClientConn(addr string, opts ...ClientOption) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr, ClientDialOptions(opts...)...)
	if err != nil {
		return nil, fmt.Errorf("grpc client for %s: %w", addr, err)
	}
	return conn, nil
}

// NewClient dials addr with ClientDialOptions and wraps the connection in a
// generated typed client, the replacement for Transport.CreateClient plus
// Send:
//
//	menu, conn, err := gossiper.NewClient(addr, menupb.NewMenuServiceClient)
//	if err != nil { return err }
//	defer conn.Close()
//	resp, err := menu.GetMenu(ctx, &menupb.GetMenuRequest{...})
func NewClient[C any](addr string, newClient func(grpc.ClientConnInterface) C, opts ...ClientOption) (C, *grpc.ClientConn, error) {
	var zero C
	if newClient == nil {
		return zero, nil, fmt.Errorf("grpc client for %s: no client constructor", addr)
	}
	conn, err := NewClientConn(addr, opts...)
	if err != nil {
		return zero, nil, err
	}
	return newClient(conn), conn, nil
}
