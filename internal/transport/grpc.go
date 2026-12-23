package transport

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// DefaultCallTimeout is the deadline a call gets when its context has none:
// on Send, and on connections from the newer client API (ClientInterceptors
// with a zero timeout). Connections built by CreateClient keep
// DefaultCallDeadline.
const DefaultCallTimeout = 10 * time.Second

// registry holds what services register once at startup. It used to be two
// bare package variables; the lock makes registering from more than one
// goroutine safe.
var registry struct {
	mu sync.RWMutex
	// sendContextMiddleware is an optional hook called on every outgoing
	// gRPC Send, to inject x-request-id, W3C traceparent, and any other
	// cross-cutting metadata.
	sendContextMiddleware func(ctx context.Context) context.Context
	// clientUnaryInterceptors are applied (in order) to every gRPC client
	// connection built by CreateClient -- unlike sendContextMiddleware they
	// also cover direct typed-client calls, not just the reflection-based
	// Send.
	clientUnaryInterceptors []grpc.UnaryClientInterceptor
	// dialled is set once a connection took a snapshot of the interceptors:
	// registering after that does not reach it.
	dialled bool
}

// RegisterSendContextMiddleware sets a function that enriches the context before
// every outgoing gRPC call made by this transport. Calling it again overwrites the
// previous registration. Safe to call before any transport is created.
func RegisterSendContextMiddleware(fn func(ctx context.Context) context.Context) {
	registry.mu.Lock()
	registry.sendContextMiddleware = fn
	registry.mu.Unlock()
}

func sendContextMiddleware() func(ctx context.Context) context.Context {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return registry.sendContextMiddleware
}

// RegisterClientUnaryInterceptor appends a client-side unary interceptor that
// CreateClient will chain onto new connections. Call before creating clients:
// connections dialled earlier keep the interceptors they were built with, and
// a warning says so.
func RegisterClientUnaryInterceptor(i grpc.UnaryClientInterceptor) {
	if i == nil {
		return
	}
	registry.mu.Lock()
	registry.clientUnaryInterceptors = append(registry.clientUnaryInterceptors, i)
	late := registry.dialled
	registry.mu.Unlock()
	if late {
		slog.Warn("gRPC client interceptor registered after connections were dialled: those connections do not get it; register at startup, before creating clients")
	}
}

// ClientUnaryInterceptors returns a copy of the registered client-side unary
// interceptors, for connections dialled outside CreateClient.
func ClientUnaryInterceptors() []grpc.UnaryClientInterceptor {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.dialled = true
	return append([]grpc.UnaryClientInterceptor(nil), registry.clientUnaryInterceptors...)
}

// ResetClientUnaryInterceptorsForTest replaces the registry. Tests only --
// production code registers once at startup and never resets.
func ResetClientUnaryInterceptorsForTest(i []grpc.UnaryClientInterceptor) {
	registry.mu.Lock()
	registry.clientUnaryInterceptors = i
	registry.dialled = false
	registry.mu.Unlock()
}

// GRPCTransport handles client-side gRPC transport.
type GRPCTransport struct {
	address string
}

func NewGRPCTransport(address string) *GRPCTransport {
	return &GRPCTransport{address: address}
}

// CreateClient creates a gRPC client using the passed constructor.
// The underlying connection includes OTel trace propagation, read-only retries,
// and a stats handler for observability.
func (g *GRPCTransport) CreateClient(clientConstructor any) (any, error) {
	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		ClientKeepalive(),
	}
	// Registered interceptors first (auth, tracing, ...), then the platform
	// ones: a default deadline and read-only retries, innermost so every
	// attempt goes out with the same metadata within the same deadline.
	chain := append(ClientUnaryInterceptors(), PlatformClientInterceptors()...)
	dialOpts = append(dialOpts, grpc.WithChainUnaryInterceptor(chain...))
	conn, err := grpc.NewClient(g.address, dialOpts...)
	if err != nil {
		return nil, errors.New("failed to connect to gRPC server: " + err.Error())
	}

	constructorValue := reflect.ValueOf(clientConstructor)
	if constructorValue.Kind() != reflect.Func {
		return nil, errors.New("clientConstructor must be a function")
	}

	clientValues := constructorValue.Call([]reflect.Value{reflect.ValueOf(conn)})
	if len(clientValues) > 0 {
		return clientValues[0].Interface(), nil
	}
	return nil, errors.New("failed to create gRPC client")
}

// Send invokes a gRPC method by name via reflection.
// If the context has no deadline, DefaultCallTimeout is applied.
//
// Deprecated: a misspelled method name fails only at run time. Call the
// generated typed client directly (gossiper.NewClient gives one with the
// platform defaults); Send keeps working until the services have moved.
func (g *GRPCTransport) Send(ctx context.Context, client any, serviceMethod string, request any) (any, error) {
	clientValue := reflect.ValueOf(client)
	method := clientValue.MethodByName(serviceMethod)
	if !method.IsValid() {
		return nil, errors.New("invalid service method: " + serviceMethod)
	}

	if mw := sendContextMiddleware(); mw != nil {
		ctx = mw(ctx)
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultCallTimeout)
		defer cancel()
	}

	reqValue := reflect.ValueOf(request)
	if !reqValue.IsValid() {
		return nil, errors.New("invalid request for method: " + serviceMethod)
	}

	returnValues := method.Call([]reflect.Value{reflect.ValueOf(ctx), reqValue})
	if len(returnValues) > 1 && returnValues[1].Interface() != nil {
		err := returnValues[1].Interface().(error)
		slog.Error("gRPC call failed", "method", serviceMethod, "target", g.address, "error", err)
		return nil, err
	}
	return returnValues[0].Interface(), nil
}
