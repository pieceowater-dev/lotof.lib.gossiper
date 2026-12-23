package gossiper

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"os"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// ServiceAuthMetadataKey is the gRPC metadata key carrying the shared
// service-to-service auth token.
const ServiceAuthMetadataKey = "x-service-auth"

// ServiceAuthClientInterceptor returns a client-side unary interceptor that
// attaches `secret` on every outgoing call as ServiceAuthMetadataKey. If
// `secret` is empty it is a no-op, so a not-yet-configured deployment keeps
// working. Register it once via RegisterClientUnaryInterceptor.
func ServiceAuthClientInterceptor(secret string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if secret != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, ServiceAuthMetadataKey, secret)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// ServiceAuthSecretRequired reports whether an empty service-auth secret (or
// any other secret read through SecretEnv) is a startup error for the given
// ENVIRONMENT value. Only an explicit development value ("development", "dev",
// "local", "test") may run without secrets; anything else may not.
//
// An empty value is decided by where the process runs. Inside Kubernetes (the
// kubelet always sets KUBERNETES_SERVICE_HOST) it counts as production: a
// ConfigMap that lost its ENVIRONMENT line must not silently switch service
// auth off. Outside a cluster it still counts as development, because the
// services' local .env files mostly do not set ENVIRONMENT, and a warning says
// so once per process.
func ServiceAuthSecretRequired(environment string) bool {
	return secretsRequired(environment, os.Getenv(kubernetesHostEnv) != "")
}

// kubernetesHostEnv is set by the kubelet in every container of a pod.
const kubernetesHostEnv = "KUBERNETES_SERVICE_HOST"

var emptyEnvironmentWarning sync.Once

func secretsRequired(environment string, inCluster bool) bool {
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "dev", "development", "local", "test":
		return false
	case "":
		emptyEnvironmentWarning.Do(func() {
			if inCluster {
				slog.Error("ENVIRONMENT is empty inside Kubernetes: treated as production, so empty secrets stop the service")
				return
			}
			slog.Warn("ENVIRONMENT is empty outside Kubernetes: treated as development, so empty secrets are allowed; set ENVIRONMENT=development to say so explicitly")
		})
		return inCluster
	}
	return true
}

// MissingSecretError is returned when a required secret is empty outside
// development. It names the variable, never a value.
type MissingSecretError struct {
	Variable string
}

func (e *MissingSecretError) Error() string {
	return "required secret " + e.Variable + " is not set; empty values are allowed only when ENVIRONMENT=development"
}

// Service-auth modes for ServiceAuthServerInterceptorWithMode.
const (
	// ServiceAuthEnforce rejects a call without a valid token with
	// codes.Unauthenticated.
	ServiceAuthEnforce = "enforce"
	// ServiceAuthReport lets such a call through but logs a warning naming the
	// method and the peer. Use it to switch a service on safely: set the
	// secret in report mode, confirm no warnings appear under real traffic
	// (every caller already sends the token), then switch to enforce.
	ServiceAuthReport = "report"
)

// ServiceAuthServerInterceptor returns a server-side unary interceptor that
// rejects calls whose ServiceAuthMetadataKey metadata does not equal
// `secret`. It is ServiceAuthServerInterceptorWithMode in enforce mode.
func ServiceAuthServerInterceptor(secret string, exemptPrefixes ...string) grpc.UnaryServerInterceptor {
	return ServiceAuthServerInterceptorWithMode(secret, ServiceAuthEnforce, exemptPrefixes...)
}

// ServiceAuthServerInterceptorWithMode is NewServiceAuthServerInterceptor for
// callers that cannot handle the error: when the secret is required and empty
// it logs and stops the process, as it always has. New code should call
// NewServiceAuthServerInterceptor and let main decide.
func ServiceAuthServerInterceptorWithMode(secret, mode string, exemptPrefixes ...string) grpc.UnaryServerInterceptor {
	interceptor, err := NewServiceAuthServerInterceptor(secret, mode, exemptPrefixes...)
	if err != nil {
		slog.Error("refusing to start: SERVICE_AUTH_SECRET is empty, so service-to-service auth would be switched off")
		os.Exit(1)
	}
	return interceptor
}

// NewServiceAuthServerInterceptor checks the ServiceAuthMetadataKey metadata
// against `secret`:
//
//   - `secret` empty            -> no-op (allow all) in development only; outside
//     it a *MissingSecretError is returned, so a lost or mistyped secret can
//     never silently switch the check off (see ServiceAuthSecretRequired).
//   - method in `exemptPrefixes` -> allowed without a token (health checks,
//     reflection, any genuinely public RPC). Matched by prefix on the full
//     method string, e.g. "/grpc.health.v1.Health/".
//   - otherwise a missing/invalid token is rejected (ServiceAuthEnforce) or
//     logged and allowed (ServiceAuthReport). Any other mode value, including
//     "", means enforce -- a typo must not silently turn the check off.
func NewServiceAuthServerInterceptor(secret, mode string, exemptPrefixes ...string) (grpc.UnaryServerInterceptor, error) {
	auth, err := NewServiceAuth(secret, mode, exemptPrefixes...)
	if err != nil {
		return nil, err
	}
	return auth.Unary(), nil
}

// NewServiceAuthStreamServerInterceptor is NewServiceAuthServerInterceptor for
// streaming RPCs: the same secret rule, modes and exempt prefixes.
func NewServiceAuthStreamServerInterceptor(secret, mode string, exemptPrefixes ...string) (grpc.StreamServerInterceptor, error) {
	auth, err := NewServiceAuth(secret, mode, exemptPrefixes...)
	if err != nil {
		return nil, err
	}
	return auth.Stream(), nil
}

// ServiceAuth is the service-to-service check built once, so unary and
// streaming calls are held to exactly the same rule. Hand it to
// NewGRPCServerWithConfig (GRPCServerConfig.ServiceAuth), which puts it on
// both interceptor chains; Unary and Stream are there for servers assembled
// by hand.
type ServiceAuth struct {
	secret string
	report bool
	exempt []string
}

// NewServiceAuth checks the ServiceAuthMetadataKey metadata against secret,
// with the rules of NewServiceAuthServerInterceptor: an empty secret is a
// *MissingSecretError outside development (a no-op inside it), exemptPrefixes
// pass without a token, mode ServiceAuthReport logs instead of refusing and
// any other mode enforces.
func NewServiceAuth(secret, mode string, exemptPrefixes ...string) (*ServiceAuth, error) {
	if secret == "" && ServiceAuthSecretRequired(os.Getenv("ENVIRONMENT")) {
		return nil, &MissingSecretError{Variable: "SERVICE_AUTH_SECRET"}
	}
	return &ServiceAuth{secret: secret, report: mode == ServiceAuthReport, exempt: append([]string(nil), exemptPrefixes...)}, nil
}

// Unary is the check as a unary server interceptor.
func (a *ServiceAuth) Unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := a.check(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// Stream is the check as a stream server interceptor. It runs once, when the
// stream opens, on the metadata the caller sent with it.
func (a *ServiceAuth) Stream() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := a.check(ss.Context(), info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

// check is the rule itself. A nil ServiceAuth (an error from NewServiceAuth
// that was ignored) refuses every call: failing loudly beats running without
// the check.
func (a *ServiceAuth) check(ctx context.Context, method string) error {
	if a == nil {
		return status.Error(codes.Unauthenticated, "service auth: not configured")
	}
	if a.secret == "" {
		return nil
	}
	for _, p := range a.exempt {
		if p != "" && strings.HasPrefix(method, p) {
			return nil
		}
	}
	md, _ := metadata.FromIncomingContext(ctx)
	got := ""
	if v := md.Get(ServiceAuthMetadataKey); len(v) > 0 {
		got = v[0]
	}
	if secretsEqual(got, a.secret) {
		return nil
	}
	if a.report {
		reason := "invalid token"
		if got == "" {
			reason = "missing token"
		}
		caller := ""
		if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
			caller = p.Addr.String()
		}
		slog.Warn("service auth: call without a valid token (report mode, allowed)",
			slog.String("method", method),
			slog.String("reason", reason),
			slog.String("peer", caller),
		)
		return nil
	}
	return status.Error(codes.Unauthenticated, "service auth: missing or invalid "+ServiceAuthMetadataKey)
}

// secretsEqual compares a presented secret with the expected one in constant
// time (crypto/subtle). Only a length difference returns early, and the
// length of the secret is not what protects it.
func secretsEqual(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// SecretEnv is RequireSecretEnv for callers that cannot handle the error: when
// the secret is required and empty it logs the variable's name (never its
// value) and stops the process, as it always has. New code should call
// RequireSecretEnv and let main decide.
func SecretEnv(key string) string {
	return secretEnv(key, os.Getenv, os.Exit)
}

// RequireSecretEnv reads a secret-bearing environment variable
// (APP_BUNDLE_SECRET, JWT_SECRET_KEY, a DSN with a password, ...). There is
// deliberately no fallback value: a default compiled into the binary is a
// credential everyone who can read the repository knows. An empty value is
// accepted in development only (see ServiceAuthSecretRequired); anywhere else
// it returns a *MissingSecretError naming the variable.
func RequireSecretEnv(key string) (string, error) {
	return requireSecretEnv(key, os.Getenv)
}

func requireSecretEnv(key string, getenv func(string) string) (string, error) {
	value := getenv(key)
	if value == "" && secretsRequired(getenv("ENVIRONMENT"), getenv(kubernetesHostEnv) != "") {
		return "", &MissingSecretError{Variable: key}
	}
	return value, nil
}

func secretEnv(key string, getenv func(string) string, exit func(int)) string {
	value, err := requireSecretEnv(key, getenv)
	if err != nil {
		slog.Error("refusing to start: a required secret is not set", slog.String("variable", key),
			slog.String("hint", "set it in the service's Secret; empty values are allowed only when ENVIRONMENT=development"))
		exit(1)
	}
	return value
}
