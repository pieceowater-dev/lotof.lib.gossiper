package gossiper

import (
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

const (
	// grpcServerMaxConnectionAge forces every caller's HTTP/2 connection to
	// gracefully cycle (GOAWAY, then a fresh connection with a fresh HPACK
	// encoder) instead of living indefinitely. golang.org/x/net's HPACK
	// encoder panics ("id <= evictCount") in the *client's* transport
	// goroutine once a single connection has accumulated enough table
	// evictions -- a crash no recover() can catch -- so bounding connection
	// age on the server side is what keeps the calling gateway alive.
	grpcServerMaxConnectionAge = 15 * time.Minute
	// grpcServerMaxConnectionAgeGrace lets in-flight RPCs finish before the
	// aged-out connection is closed. Every LOTOF RPC is unary, so this only
	// has to cover one slow call, not a long-lived stream.
	grpcServerMaxConnectionAgeGrace = 15 * time.Second
	// grpcServerMinClientPingInterval is the fastest keepalive ping rate the
	// server tolerates from a client.
	grpcServerMinClientPingInterval = 10 * time.Second
	// grpcServerMaxRecvMsgSize caps one inbound message. The grpc default
	// is 4MB; 8MB leaves room for the largest legitimate payloads while
	// keeping a hostile caller from buying an OOM kill (pods run at 512Mi).
	grpcServerMaxRecvMsgSize = 8 << 20
	// grpcServerMaxConcurrentStreams bounds in-flight RPCs per connection.
	grpcServerMaxConcurrentStreams = 256

	// GRPCReflectionEnv switches gRPC server reflection on when set to a
	// true value (1, true, yes, on). Off by default: reflection hands the
	// full RPC schema to anyone who can reach the port.
	GRPCReflectionEnv = "GRPC_REFLECTION_ENABLED"
)

func grpcReflectionEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(GRPCReflectionEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// streamExemptPrefixes are the streaming methods every server may serve
// without a stream guard: the health service (Watch) and server reflection,
// which the unary service-auth call sites exempt as well.
var streamExemptPrefixes = []string{"/grpc.health.v1.Health/", "/grpc.reflection."}

// refuseUnguardedStreams stands in for a stream guard when the server was
// given none. The interceptors handed to NewGRPCServer are unary and cannot
// check a stream, so rather than serve a streaming RPC unchecked the server
// refuses it. Health and reflection streams stay open.
func refuseUnguardedStreams() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		for _, p := range streamExemptPrefixes {
			if strings.HasPrefix(info.FullMethod, p) {
				return handler(srv, ss)
			}
		}
		return status.Error(codes.Unimplemented, "streaming calls are not enabled on this server: build it with NewGRPCServerWithConfig and a ServiceAuth")
	}
}

// GRPCServerConfig is the explicit form of NewGRPCServer's arguments.
type GRPCServerConfig struct {
	// ServiceAuth checks the service-to-service token on unary and streaming
	// calls alike (see NewServiceAuth). It runs right after recovery and
	// error sanitizing, before Unary and Stream.
	ServiceAuth *ServiceAuth
	// Unary interceptors run after ServiceAuth, in the given order.
	Unary []grpc.UnaryServerInterceptor
	// Stream interceptors run after ServiceAuth, in the given order.
	//
	// With neither ServiceAuth nor Stream set, streaming calls other than
	// health and reflection are refused with codes.Unimplemented: nothing
	// would check them.
	Stream []grpc.StreamServerInterceptor
}

// NewGRPCServer builds an inbound gRPC server with the baseline every LOTOF
// service needs, so it can't drift between repositories:
//
//   - keepalive MaxConnectionAge 15m / grace 15s (see grpcServerMaxConnectionAge),
//     and client pings accepted every 10s (see grpcServerMinClientPingInterval);
//   - RecoveryUnaryServerInterceptor as the outermost interceptor, followed by
//     `interceptors` in the given order -- a panic anywhere in the chain or
//     the handler becomes codes.Internal instead of killing the process;
//   - ErrorSanitizer (unary and stream) right after it: a non-status error
//     becomes a bare codes.Internal and is logged, status errors pass as is;
//   - the standard gRPC health service, starting NOT_SERVING -- the caller
//     flips it to SERVING once the service has finished starting;
//   - MaxRecvMsgSize 8MB and MaxConcurrentStreams 256;
//   - server reflection, only when GRPC_REFLECTION_ENABLED is true (dev).
//
// `interceptors` are unary, so they cannot guard a streaming call: streaming
// RPCs other than health and reflection are refused (codes.Unimplemented).
// A service that serves streams uses NewGRPCServerWithConfig with a
// ServiceAuth, which checks unary and streaming calls with the same rule.
//
// Register the service's own handlers on the returned server as usual.
func NewGRPCServer(interceptors ...grpc.UnaryServerInterceptor) (*grpc.Server, *health.Server) {
	return NewGRPCServerWithConfig(GRPCServerConfig{Unary: interceptors})
}

// NewGRPCServerWithConfig is NewGRPCServer with the service-to-service check
// on both interceptor chains:
//
//	auth, err := gossiper.NewServiceAuth(secret, mode, "/grpc.health.v1.Health/", "/grpc.reflection.")
//	if err != nil { return err }
//	server, health := gossiper.NewGRPCServerWithConfig(gossiper.GRPCServerConfig{
//		ServiceAuth: auth,
//		Unary:       []grpc.UnaryServerInterceptor{ /* the service's own */ },
//	})
//
// Unary chain: recovery, error sanitizer, ServiceAuth, Unary. Stream chain:
// recovery, error sanitizer, ServiceAuth, Stream (or the refusal described on
// GRPCServerConfig.Stream). Everything else is as in NewGRPCServer.
func NewGRPCServerWithConfig(cfg GRPCServerConfig) (*grpc.Server, *health.Server) {
	unary := []grpc.UnaryServerInterceptor{RecoveryUnaryServerInterceptor(), ErrorSanitizerUnaryServerInterceptor()}
	stream := []grpc.StreamServerInterceptor{RecoveryStreamServerInterceptor(), ErrorSanitizerStreamServerInterceptor()}
	if cfg.ServiceAuth != nil {
		unary = append(unary, cfg.ServiceAuth.Unary())
		stream = append(stream, cfg.ServiceAuth.Stream())
	}
	unary = append(unary, cfg.Unary...)
	if cfg.ServiceAuth == nil && len(cfg.Stream) == 0 {
		stream = append(stream, refuseUnguardedStreams())
	}
	stream = append(stream, cfg.Stream...)

	server := grpc.NewServer(
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      grpcServerMaxConnectionAge,
			MaxConnectionAgeGrace: grpcServerMaxConnectionAgeGrace,
		}),
		// Accept client keepalive pings as often as every 10s, even with no
		// call in flight. The default (at most one per 5 minutes) answers
		// faster pings with GOAWAY "too_many_pings"; clients need them to
		// notice a connection to a pod that is already gone.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             grpcServerMinClientPingInterval,
			PermitWithoutStream: true,
		}),
		grpc.MaxRecvMsgSize(grpcServerMaxRecvMsgSize),
		grpc.MaxConcurrentStreams(grpcServerMaxConcurrentStreams),
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(stream...),
	)

	healthServer := health.NewServer()
	healthgrpc.RegisterHealthServer(server, healthServer)
	healthServer.SetServingStatus("", healthgrpc.HealthCheckResponse_NOT_SERVING)
	if grpcReflectionEnabled() {
		reflection.Register(server)
	}

	return server, healthServer
}
