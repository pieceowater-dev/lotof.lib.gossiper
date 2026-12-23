package transport

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// registerMarkedService registers gossiper.retrytest.Svc in the global
// registry, the way generated code does at init: CreateThing is IDEMPOTENT,
// ListThings NO_SIDE_EFFECTS, GetThing and DeleteThing carry no mark.
var registerMarkedService = sync.OnceValue(func() error {
	method := func(name string, level *descriptorpb.MethodOptions_IdempotencyLevel) *descriptorpb.MethodDescriptorProto {
		m := &descriptorpb.MethodDescriptorProto{
			Name:       proto.String(name),
			InputType:  proto.String(".gossiper.retrytest.Msg"),
			OutputType: proto.String(".gossiper.retrytest.Msg"),
		}
		if level != nil {
			m.Options = &descriptorpb.MethodOptions{IdempotencyLevel: level}
		}
		return m
	}
	fdp := &descriptorpb.FileDescriptorProto{
		Name:        proto.String("gossiper/retrytest.proto"),
		Package:     proto.String("gossiper.retrytest"),
		Syntax:      proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("Msg")}},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("Svc"),
			Method: []*descriptorpb.MethodDescriptorProto{
				method("CreateThing", descriptorpb.MethodOptions_IDEMPOTENT.Enum()),
				method("ListThings", descriptorpb.MethodOptions_NO_SIDE_EFFECTS.Enum()),
				method("GetThing", nil),
				method("DeleteThing", descriptorpb.MethodOptions_IDEMPOTENCY_UNKNOWN.Enum()),
			},
		}},
	}
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		return err
	}
	return protoregistry.GlobalFiles.RegisterFile(fd)
})

func attempts(t *testing.T, icpt grpc.UnaryClientInterceptor, method string, opts ...grpc.CallOption) int {
	t.Helper()
	calls := 0
	invoker := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		calls++
		return status.Error(codes.Unavailable, "down")
	}
	_ = icpt(context.Background(), method, nil, nil, nil, invoker, opts...)
	return calls
}

func TestRetryPolicy_ProtoMarks(t *testing.T) {
	if err := registerMarkedService(); err != nil {
		t.Fatal(err)
	}
	strict := RetryUnaryClientInterceptor(StrictRetryPolicy())
	legacy := RetryReadsUnaryClientInterceptor()
	for method, want := range map[string][2]int{
		// method: {strict, legacy}
		"/gossiper.retrytest.Svc/CreateThing": {3, 3},
		"/gossiper.retrytest.Svc/ListThings":  {3, 3},
		"/gossiper.retrytest.Svc/GetThing":    {1, 3},
		"/gossiper.retrytest.Svc/DeleteThing": {1, 1},
		"/unknown.Svc/GetThing":               {1, 3},
		"malformed":                           {1, 1},
	} {
		if got := attempts(t, strict, method); got != want[0] {
			t.Errorf("strict %s: %d attempts, want %d", method, got, want[0])
		}
		if got := attempts(t, legacy, method); got != want[1] {
			t.Errorf("default %s: %d attempts, want %d", method, got, want[1])
		}
	}
}

func TestRetryPolicy_DefaultDenyCoversSideEffectReads(t *testing.T) {
	icpt := RetryReadsUnaryClientInterceptor()
	for _, m := range []string{
		"/hub.Catalog/ResolveCardReport", "/hub.Catalog/ResolveOwnerRequest",
		"/atrace.Routes/ValidateRoutePass", "/pages.Domains/CheckDomain",
		"/contacts.Bonus/VerifyPin", "/contacts.Identity/VerifyIdentity", "/hub.Links/ResolveDeepLink",
	} {
		if got := attempts(t, icpt, m); got != 1 {
			t.Errorf("%s changes something on every call and must not be repeated, got %d attempts", m, got)
		}
	}
	if got := attempts(t, icpt, "/hub.Members/ResolveRole"); got != 3 {
		t.Errorf("ResolveRole stays retryable, got %d attempts", got)
	}
}

func TestRetryPolicy_AllowAndDeny(t *testing.T) {
	p := StrictRetryPolicy()
	p.Allow = []string{"/x.Y/CreateThing", "Upsert"}
	p.Deny = append(p.Deny, "GetThing")
	icpt := RetryUnaryClientInterceptor(p)
	if got := attempts(t, icpt, "/x.Y/CreateThing"); got != 3 {
		t.Errorf("a full name in Allow is repeated, got %d", got)
	}
	if got := attempts(t, icpt, "/z.W/Upsert"); got != 3 {
		t.Errorf("a bare name in Allow is repeated, got %d", got)
	}
	legacyWithDeny := DefaultRetryPolicy()
	legacyWithDeny.Deny = append(legacyWithDeny.Deny, "GetThing")
	if got := attempts(t, RetryUnaryClientInterceptor(legacyWithDeny), "/x.Y/GetThing"); got != 1 {
		t.Errorf("Deny wins over the name rule, got %d", got)
	}
	if !DefaultRetryPolicy().Retryable("/x.Y/ListThings") || StrictRetryPolicy().Retryable("/x.Y/ListThingsUnmarked") {
		t.Error("Retryable must follow the policy")
	}
}

func TestRetry_PerCallOptions(t *testing.T) {
	icpt := RetryReadsUnaryClientInterceptor()
	if got := attempts(t, icpt, "/x.Y/GetThing", NoRetry()); got != 1 {
		t.Errorf("NoRetry must stop a retryable call, got %d", got)
	}
	if got := attempts(t, icpt, "/x.Y/CreateOrder", RetryOnUnavailable()); got != 3 {
		t.Errorf("RetryOnUnavailable must repeat any call, got %d", got)
	}
	if got := attempts(t, icpt, "/x.Y/GetThing", RetryOnUnavailable(), NoRetry()); got != 1 {
		t.Errorf("the last per-call option wins, got %d", got)
	}
}

func TestClientInterceptors_DefaultTimeout(t *testing.T) {
	var got time.Time
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		got, _ = ctx.Deadline()
		return nil
	}
	chain := ClientInterceptors(0, DefaultRetryPolicy())
	_ = chain[0](context.Background(), "/x.Y/Z", nil, nil, nil, invoker)
	if left := time.Until(got); left > DefaultCallTimeout || left < DefaultCallTimeout-time.Second {
		t.Fatalf("a zero timeout means DefaultCallTimeout, got %v", left)
	}
	chain = ClientInterceptors(2*time.Second, DefaultRetryPolicy())
	_ = chain[0](context.Background(), "/x.Y/Z", nil, nil, nil, invoker)
	if left := time.Until(got); left > 2*time.Second || left < time.Second {
		t.Fatalf("an explicit timeout must be used, got %v", left)
	}
}

func TestRegistry_ConcurrentRegistrationAndLateWarning(t *testing.T) {
	saved := ClientUnaryInterceptors()
	t.Cleanup(func() { ResetClientUnaryInterceptorsForTest(saved) })
	ResetClientUnaryInterceptorsForTest(nil)

	noop := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			RegisterClientUnaryInterceptor(noop)
			RegisterSendContextMiddleware(func(ctx context.Context) context.Context { return ctx })
		}()
	}
	wg.Wait()
	ResetClientUnaryInterceptorsForTest(ClientUnaryInterceptors()[:0])

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	RegisterClientUnaryInterceptor(noop)
	if buf.Len() != 0 {
		t.Fatalf("registering before any dial must not warn, got %q", buf.String())
	}
	_ = ClientUnaryInterceptors() // a connection takes its snapshot
	RegisterClientUnaryInterceptor(noop)
	if !strings.Contains(buf.String(), "registered after connections were dialled") {
		t.Fatalf("registering after a dial must warn, got %q", buf.String())
	}
	RegisterSendContextMiddleware(nil)
}
