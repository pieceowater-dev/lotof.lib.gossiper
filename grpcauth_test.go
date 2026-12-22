package gossiper

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func srvIntercept(t *testing.T, secret, sent, method string, exempt ...string) error {
	t.Helper()
	i := ServiceAuthServerInterceptor(secret, exempt...)
	ctx := context.Background()
	if sent != "" {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(ServiceAuthMetadataKey, sent))
	}
	_, err := i(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) { return nil, nil })
	return err
}

func TestServiceAuthServer_NoSecret_AllowsAll(t *testing.T) {
	t.Setenv("ENVIRONMENT", "development")
	if err := srvIntercept(t, "", "", "/x.Y/Z"); err != nil {
		t.Fatalf("no-secret must be a no-op, got %v", err)
	}
}

func TestServiceAuthServer_Enforces(t *testing.T) {
	if err := srvIntercept(t, "topsecret", "topsecret", "/x.Y/Z"); err != nil {
		t.Fatalf("correct token must pass, got %v", err)
	}
	if err := srvIntercept(t, "topsecret", "wrong", "/x.Y/Z"); err == nil {
		t.Fatal("wrong token must be rejected")
	}
	if err := srvIntercept(t, "topsecret", "", "/x.Y/Z"); err == nil {
		t.Fatal("missing token must be rejected")
	}
}

func TestServiceAuthServer_ExemptPrefix(t *testing.T) {
	if err := srvIntercept(t, "topsecret", "", "/grpc.health.v1.Health/Check", "/grpc.health.v1.Health/"); err != nil {
		t.Fatalf("exempt method must pass without a token, got %v", err)
	}
}

func TestServiceAuthClient_AppendsWhenSet(t *testing.T) {
	got := ""
	inv := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		if v := md.Get(ServiceAuthMetadataKey); len(v) > 0 {
			got = v[0]
		}
		return nil
	}
	_ = ServiceAuthClientInterceptor("abc")(context.Background(), "/x/y", nil, nil, nil, inv)
	if got != "abc" {
		t.Fatalf("client interceptor did not attach the token, got %q", got)
	}
	got = ""
	_ = ServiceAuthClientInterceptor("")(context.Background(), "/x/y", nil, nil, nil, inv)
	if got != "" {
		t.Fatalf("empty secret must not attach anything, got %q", got)
	}
}

func srvInterceptMode(t *testing.T, secret, mode, sent string) (called bool, err error) {
	t.Helper()
	i := ServiceAuthServerInterceptorWithMode(secret, mode, "/grpc.health.v1.Health/")
	ctx := context.Background()
	if sent != "" {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(ServiceAuthMetadataKey, sent))
	}
	_, err = i(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/x.Y/Z"}, func(context.Context, any) (any, error) {
		called = true
		return nil, nil
	})
	return called, err
}

func TestServiceAuthServer_ReportModeAllowsButLogs(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	called, err := srvInterceptMode(t, "topsecret", ServiceAuthReport, "")
	if err != nil || !called {
		t.Fatalf("report mode must let a call without a token through, got called=%v err=%v", called, err)
	}
	if !strings.Contains(buf.String(), "report mode") || !strings.Contains(buf.String(), "missing token") {
		t.Fatalf("report mode must log the unauthenticated call, got %q", buf.String())
	}

	buf.Reset()
	if called, err := srvInterceptMode(t, "topsecret", ServiceAuthReport, "topsecret"); err != nil || !called {
		t.Fatalf("a valid token must pass in report mode, got called=%v err=%v", called, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("a valid token must not be logged, got %q", buf.String())
	}
}

func TestServiceAuthServer_UnknownModeEnforces(t *testing.T) {
	for _, mode := range []string{"", "enforce", "Report", "off"} {
		if called, err := srvInterceptMode(t, "topsecret", mode, ""); err == nil || called {
			t.Fatalf("mode %q must enforce (fail closed), got called=%v err=%v", mode, called, err)
		}
	}
}

func TestWithClientInterceptors_AppliesRegisteredOnes(t *testing.T) {
	saved := transport.ClientUnaryInterceptors()
	t.Cleanup(func() { transport.ResetClientUnaryInterceptorsForTest(saved) })
	transport.ResetClientUnaryInterceptorsForTest(nil)
	RegisterClientUnaryInterceptor(ServiceAuthClientInterceptor("abc"))

	lis := bufconn.Listen(1 << 20)
	srv, _ := NewGRPCServer(ServiceAuthServerInterceptor("abc"))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	dial := func(opts ...grpc.DialOption) error {
		conn, err := grpc.NewClient("passthrough:///bufnet", append([]grpc.DialOption{
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		}, opts...)...)
		if err != nil {
			return err
		}
		defer conn.Close()
		// A registered, non-exempt method (unknown methods are answered with
		// Unimplemented by grpc-go before any interceptor runs).
		_, err = healthgrpc.NewHealthClient(conn).Check(context.Background(), &healthgrpc.HealthCheckRequest{})
		return err
	}
	if code := status.Code(dial()); code != codes.Unauthenticated {
		t.Fatalf("a plain dial must go out without the token, got %v", code)
	}
	if err := dial(WithClientInterceptors()); err != nil {
		t.Fatalf("WithClientInterceptors must attach the registered token, got %v", err)
	}
}

func TestServiceAuthSecretRequired(t *testing.T) {
	for env, want := range map[string]bool{"development": false, "Dev": false, "local": false, "test": false, "production": true, "prod": true, "staging": true} {
		for _, inCluster := range []bool{false, true} {
			if got := secretsRequired(env, inCluster); got != want {
				t.Errorf("%q (in cluster %v): got %v, want %v", env, inCluster, got, want)
			}
		}
	}
	// An empty ENVIRONMENT is production inside Kubernetes (a ConfigMap that lost the line must not switch the checks
	// off) and development on a laptop, where the services' .env files mostly do not set it.
	if !secretsRequired("", true) {
		t.Error("an empty ENVIRONMENT inside Kubernetes must require secrets")
	}
	if secretsRequired("  ", false) {
		t.Error("an empty ENVIRONMENT outside Kubernetes must stay development")
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "10.100.0.1")
	if !ServiceAuthSecretRequired("") {
		t.Error("ServiceAuthSecretRequired must read KUBERNETES_SERVICE_HOST")
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if ServiceAuthSecretRequired("") {
		t.Error("without KUBERNETES_SERVICE_HOST an empty ENVIRONMENT is development")
	}
}

func TestNewServiceAuthServerInterceptor_ReturnsErrorInsteadOfExiting(t *testing.T) {
	t.Setenv("ENVIRONMENT", "production")
	i, err := NewServiceAuthServerInterceptor("", ServiceAuthEnforce)
	var missing *MissingSecretError
	if i != nil || !errors.As(err, &missing) || missing.Variable != "SERVICE_AUTH_SECRET" {
		t.Fatalf("an empty secret in production must be an error naming the variable, got %v, %v", i, err)
	}
	if i, err := NewServiceAuthServerInterceptor("topsecret", ServiceAuthEnforce); err != nil || i == nil {
		t.Fatalf("a set secret must build the interceptor, got %v", err)
	}

	t.Setenv("ENVIRONMENT", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.100.0.1")
	if _, err := NewServiceAuthServerInterceptor("", ServiceAuthEnforce); err == nil {
		t.Fatal("an empty ENVIRONMENT inside Kubernetes must not switch service auth off")
	}
	t.Setenv("ENVIRONMENT", "development")
	if i, err := NewServiceAuthServerInterceptor("", ServiceAuthEnforce); err != nil || i == nil {
		t.Fatalf("development may run without a secret, got %v", err)
	}
}

func TestSecretEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	exited := 0
	exit := func(int) { exited++ }

	env["ENVIRONMENT"] = "production"
	env["X_SECRET"] = "value"
	if got := secretEnv("X_SECRET", get, exit); got != "value" || exited != 0 {
		t.Fatalf("a set secret must be returned, got %q exited=%d", got, exited)
	}
	secretEnv("MISSING", get, exit)
	if exited != 1 {
		t.Fatal("an empty secret outside development must stop the service")
	}
	env["ENVIRONMENT"] = "development"
	secretEnv("MISSING", get, exit)
	delete(env, "ENVIRONMENT")
	secretEnv("MISSING", get, exit)
	if exited != 1 {
		t.Fatal("an empty secret in development (or with no ENVIRONMENT outside Kubernetes) must be allowed")
	}
	env["KUBERNETES_SERVICE_HOST"] = "10.100.0.1"
	secretEnv("MISSING", get, exit)
	if exited != 2 {
		t.Fatal("an empty secret with no ENVIRONMENT inside Kubernetes must stop the service")
	}
}

func TestRequireSecretEnv(t *testing.T) {
	env := map[string]string{"ENVIRONMENT": "production", "X_SECRET": "s3cr3t-x"}
	get := func(k string) string { return env[k] }
	if v, err := requireSecretEnv("X_SECRET", get); v != "s3cr3t-x" || err != nil {
		t.Fatalf("a set secret must be returned, got %q, %v", v, err)
	}
	_, err := requireSecretEnv("MISSING", get)
	var missing *MissingSecretError
	if !errors.As(err, &missing) || missing.Variable != "MISSING" {
		t.Fatalf("an empty secret in production must be a MissingSecretError naming it, got %v", err)
	}
	if strings.Contains(err.Error(), "s3cr3t") {
		t.Fatal("the error must not carry any secret value")
	}
	env["ENVIRONMENT"] = "local"
	if v, err := requireSecretEnv("MISSING", get); v != "" || err != nil {
		t.Fatalf("local may run without the secret, got %q, %v", v, err)
	}
}
