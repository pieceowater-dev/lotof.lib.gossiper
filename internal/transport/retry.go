package transport

import (
	"context"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	retryMaxAttempts    = 3
	retryInitialBackoff = 100 * time.Millisecond
	retryMaxBackoff     = time.Second
)

// readPrefixes mark RPCs that only read: repeating one can't create a
// duplicate or change state. The platform's RPC names follow this convention
// (checked against every rpc in the lotof.*.proto repositories).
var readPrefixes = []string{"Get", "List", "Find", "Search", "Count", "Check", "Is", "Has", "Exists", "Lookup", "Read", "Resolve", "Validate", "Verify"}

// defaultRetryDeny are read-named RPCs that still change something on every
// call -- attempt counters, codes sent, click tracking, moderation decisions,
// recorded route passes, a domain reconciler step -- and are never repeated.
var defaultRetryDeny = []string{
	"VerifyPin", "VerifyIdentity", "ResolveDeepLink",
	"ResolveCardReport", "ResolveOwnerRequest", "ValidateRoutePass", "CheckDomain",
}

// DefaultRetryDeny returns the methods no policy built by DefaultRetryPolicy
// or StrictRetryPolicy repeats.
func DefaultRetryDeny() []string {
	return append([]string(nil), defaultRetryDeny...)
}

// RetryPolicy decides which calls may be repeated after codes.Unavailable.
// A call is repeated when, in this order:
//
//  1. a per-call option says so: NoRetry() never, RetryOnUnavailable()
//     always;
//  2. the method is not in Deny;
//  3. the method is in Allow, or its proto definition carries
//     `option idempotency_level = NO_SIDE_EFFECTS;` (or IDEMPOTENT), or
//     ByName is set and its name starts with a read verb (Get, List, Find,
//     Search, Count, Check, Is, Has, Exists, Lookup, Read, Resolve,
//     Validate, Verify).
//
// Allow and Deny take a full method ("/pkg.Service/Method") or a bare name.
type RetryPolicy struct {
	Allow  []string
	Deny   []string
	ByName bool
}

// DefaultRetryPolicy is what every connection has always had: read-named
// methods and methods marked idempotent in proto are repeated, except the
// DefaultRetryDeny list.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{Deny: DefaultRetryDeny(), ByName: true}
}

// StrictRetryPolicy ignores method names: only methods marked
// NO_SIDE_EFFECTS or IDEMPOTENT in their proto (or listed in Allow, or
// called with RetryOnUnavailable) are repeated. Switch to it once the protos
// a service calls carry the marks.
func StrictRetryPolicy() RetryPolicy {
	return RetryPolicy{Deny: DefaultRetryDeny()}
}

// Retryable reports whether the policy lets fullMethod be repeated, leaving
// per-call options aside.
func (p RetryPolicy) Retryable(fullMethod string) bool {
	return compileRetryPolicy(p).retryable(fullMethod)
}

type compiledRetryPolicy struct {
	allow, deny map[string]bool
	byName      bool
}

func compileRetryPolicy(p RetryPolicy) compiledRetryPolicy {
	c := compiledRetryPolicy{allow: map[string]bool{}, deny: map[string]bool{}, byName: p.ByName}
	for _, m := range p.Allow {
		c.allow[m] = true
	}
	for _, m := range p.Deny {
		c.deny[m] = true
	}
	return c
}

func (c compiledRetryPolicy) retryable(fullMethod string) bool {
	name := fullMethod[strings.LastIndex(fullMethod, "/")+1:]
	if c.deny[fullMethod] || c.deny[name] {
		return false
	}
	if c.allow[fullMethod] || c.allow[name] {
		return true
	}
	if markedIdempotent(fullMethod) {
		return true
	}
	return c.byName && readNamed(name)
}

func readNamed(name string) bool {
	for _, p := range readPrefixes {
		if len(name) > len(p) && strings.HasPrefix(name, p) && name[len(p)] >= 'A' && name[len(p)] <= 'Z' {
			return true
		}
	}
	return false
}

// isRetryableMethod is DefaultRetryPolicy's answer for fullMethod.
func isRetryableMethod(fullMethod string) bool {
	return DefaultRetryPolicy().Retryable(fullMethod)
}

// idempotencyMarks caches markedIdempotent per full method name. Generated
// code registers its descriptors at init, so the answer does not change.
var idempotencyMarks sync.Map

// markedIdempotent reports whether the method's proto definition, as
// registered in protoregistry.GlobalFiles by the generated code linked into
// the binary, says NO_SIDE_EFFECTS or IDEMPOTENT.
func markedIdempotent(fullMethod string) bool {
	if v, ok := idempotencyMarks.Load(fullMethod); ok {
		return v.(bool)
	}
	marked := lookupIdempotency(fullMethod)
	idempotencyMarks.Store(fullMethod, marked)
	return marked
}

func lookupIdempotency(fullMethod string) bool {
	m := strings.TrimPrefix(fullMethod, "/")
	slash := strings.LastIndexByte(m, '/')
	if slash <= 0 || slash == len(m)-1 {
		return false
	}
	name := protoreflect.FullName(m[:slash] + "." + m[slash+1:])
	if !name.IsValid() {
		return false
	}
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if err != nil {
		return false
	}
	md, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return false
	}
	opts, ok := md.Options().(*descriptorpb.MethodOptions)
	if !ok || opts == nil {
		return false
	}
	switch opts.GetIdempotencyLevel() {
	case descriptorpb.MethodOptions_NO_SIDE_EFFECTS, descriptorpb.MethodOptions_IDEMPOTENT:
		return true
	}
	return false
}

// retryCallOption carries a per-call retry decision to the interceptor.
// grpc itself ignores it (EmptyCallOption).
type retryCallOption struct {
	grpc.EmptyCallOption
	retry bool
}

// NoRetry is a call option: this call is never repeated, whatever the policy.
func NoRetry() grpc.CallOption { return retryCallOption{retry: false} }

// RetryOnUnavailable is a call option: the caller vouches that this call is
// safe to repeat, so it is retried after codes.Unavailable even when the
// policy would not.
func RetryOnUnavailable() grpc.CallOption { return retryCallOption{retry: true} }

func retryOverride(opts []grpc.CallOption) (retry, set bool) {
	for _, o := range opts {
		if r, ok := o.(retryCallOption); ok {
			retry, set = r.retry, true
		}
	}
	return retry, set
}

// RetryUnaryClientInterceptor repeats a call that failed with
// codes.Unavailable, up to 3 attempts with exponential backoff and never past
// the call's deadline, when the policy (see RetryPolicy) or a per-call option
// allows it. Other calls are never repeated: an Unavailable after the server
// already applied a write (the connection dropped before the response) would
// otherwise duplicate it. Requests that never left the client are still
// retried transparently by grpc-go itself, for every method.
func RetryUnaryClientInterceptor(p RetryPolicy) grpc.UnaryClientInterceptor {
	policy := compileRetryPolicy(p)
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		retry := policy.retryable(method)
		if r, ok := retryOverride(opts); ok {
			retry = r
		}
		if !retry {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		backoff := retryInitialBackoff
		var err error
		for attempt := 1; ; attempt++ {
			err = invoker(ctx, method, req, reply, cc, opts...)
			if err == nil || status.Code(err) != codes.Unavailable || attempt >= retryMaxAttempts {
				return err
			}
			select {
			case <-ctx.Done():
				return err
			case <-time.After(backoff):
			}
			if backoff *= 2; backoff > retryMaxBackoff {
				backoff = retryMaxBackoff
			}
		}
	}
}

// RetryReadsUnaryClientInterceptor is RetryUnaryClientInterceptor with
// DefaultRetryPolicy: read-named and proto-marked methods are repeated,
// except DefaultRetryDeny.
func RetryReadsUnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return RetryUnaryClientInterceptor(DefaultRetryPolicy())
}

// DefaultCallDeadline bounds calls without a deadline on connections built by
// CreateClient or dialled with gossiper.WithClientInterceptors (the older
// API). It stays 60s for them so nothing that runs long today starts timing
// out; connections from the newer API (gossiper.ClientDialOptions,
// NewClientConn, NewClient) and Send use DefaultCallTimeout instead.
const DefaultCallDeadline = 60 * time.Second

// DefaultDeadlineUnaryClientInterceptor gives every call without a deadline
// one of d. Calls that already have a deadline (explicit timeouts, Send's
// default) keep theirs.
func DefaultDeadlineUnaryClientInterceptor(d time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// PlatformClientInterceptors are applied innermost on every connection built
// by CreateClient or dialled with gossiper.WithClientInterceptors: a default
// deadline (DefaultCallDeadline), then retries with DefaultRetryPolicy (which
// therefore share that deadline).
func PlatformClientInterceptors() []grpc.UnaryClientInterceptor {
	return []grpc.UnaryClientInterceptor{DefaultDeadlineUnaryClientInterceptor(DefaultCallDeadline), RetryReadsUnaryClientInterceptor()}
}

// ClientInterceptors are the platform interceptors with a chosen default
// deadline and retry policy, for the newer client API.
func ClientInterceptors(timeout time.Duration, p RetryPolicy) []grpc.UnaryClientInterceptor {
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	return []grpc.UnaryClientInterceptor{DefaultDeadlineUnaryClientInterceptor(timeout), RetryUnaryClientInterceptor(p)}
}
