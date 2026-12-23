// Package planlimits enforces the caps of a namespace's tariff when a product
// core creates something. The gateway asks Capital for the plan limits and
// forwards them on the capped create calls as the "plan-limits-bin" gRPC
// header (AppendOutgoing); the core reads them here and refuses a create past
// the cap. These are the rules the services already follow:
//
//   - the header is a JSON object, either {"features":[{"key":..,"value":..}]}
//     as Capital stores it or a flat {"max_x": 3} (a feature wins over a flat
//     key of the same name); numbers are read as float64 and cut to int64,
//     other values are skipped one by one;
//   - a key the plan does not carry, or a value of 0 or below, is no cap
//     ("limit 0 = unlimited"); "{}" is a plan without caps;
//   - rows already over the cap stay, only a new row is refused, with
//     codes.ResourceExhausted and the stable English text of Message.
//
// What is new is the missing header. A gRPC call that carries no limits is
// refused (fail closed, codes.Unavailable, the text starts with
// "plan_limits_unknown") unless it is marked as an internal call:
//
//   - another platform service calling on its own behalf marks its outgoing
//     calls, once for all of them with InternalCallsInterceptor or per call
//     with OutgoingInternal ("plan-limits-internal" header: caller and
//     reason);
//   - the service's own in-process work (a background job, a seeder) wraps
//     its context with Internal. Work that does not run inside a gRPC call at
//     all is let through even unmarked, with a warning, so a job nobody marked
//     never stops.
//
// A marked call from another service is logged at Info with the caller, the
// reason, the method and the peer; work marked with Internal is the service's
// own code and is logged at Debug. A call that carries the limits is held to
// them even when it is also marked internal. The mark is trusted from any
// caller that may reach the core at all, which is why gateways must never
// copy client headers into gRPC metadata and never register
// InternalCallsInterceptor.
//
// Adoption without breaking cross-product calls: first every service that
// calls another product registers InternalCallsInterceptor; then the core
// switches to Enforce with ReportMissing (missing limits are logged, not
// refused) and watches the "plan limits missing" warnings, which name the
// method and the peer; then it drops ReportMissing. PLAN_LIMITS_MISSING=report
// in the environment turns refusals back into warnings without a rebuild.
package planlimits

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"
)

const (
	// Header carries the plan limits JSON from the gateway to the core. The
	// "-bin" suffix lets gRPC carry Capital's non-ASCII feature labels.
	Header = "plan-limits-bin"
	// LegacyHeader is the plain spelling some gateways sent before; it is
	// read when Header is absent.
	LegacyHeader = "plan-limits"
	// InternalHeader marks a call one platform service makes to another on
	// its own behalf. Its value is "<caller>: <reason>".
	InternalHeader = "plan-limits-internal"
	// MissingEnv set to "report" makes a missing header a warning instead of
	// a refusal, for every Enforcer built without an explicit mode.
	MissingEnv = "PLAN_LIMITS_MISSING"
)

// UnknownPrefix starts the message of the refusal for missing limits, so
// callers can tell it from other Unavailable errors.
const UnknownPrefix = "plan_limits_unknown"

// Limits is the parsed header: limit key -> value.
type Limits map[string]int64

// Limit is the cap on key: ok is false when the plan does not cap it (no
// key, or a value of 0 or below).
func (l Limits) Limit(key string) (limit int64, ok bool) {
	v := l[key]
	return v, v > 0
}

// Parse reads a plan limits JSON document (see the package doc).
func Parse(raw string) (Limits, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("plan limits: %w", err)
	}
	out := make(Limits, len(doc))
	for k, v := range doc {
		if k == "features" {
			continue
		}
		var n float64
		if json.Unmarshal(v, &n) == nil {
			out[k] = int64(n)
		}
	}
	if f, ok := doc["features"]; ok {
		// Element by element: a feature whose value is not a number (a text
		// or a flag) is skipped and the numeric ones still count.
		var feats []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		}
		if json.Unmarshal(f, &feats) == nil {
			for _, ft := range feats {
				var n float64
				if ft.Key != "" && json.Unmarshal(ft.Value, &n) == nil {
					out[ft.Key] = int64(n)
				}
			}
		}
	}
	return out, nil
}

// FromContext reads the limits the incoming gRPC call carries. ok is false
// when there is no header or it does not parse.
func FromContext(ctx context.Context) (Limits, bool) {
	md, has := metadata.FromIncomingContext(ctx)
	if !has {
		return nil, false
	}
	vals := md.Get(Header)
	if len(vals) == 0 || vals[0] == "" {
		vals = md.Get(LegacyHeader)
	}
	if len(vals) == 0 || vals[0] == "" {
		return nil, false
	}
	l, err := Parse(vals[0])
	if err != nil {
		return nil, false
	}
	return l, true
}

// Message is the refusal text. Its shape is stable: the web client matches
// /plan limit reached: (\w+) \((\d+) of (\d+)\)/.
func Message(key string, current, limit int64) string {
	return fmt.Sprintf("plan limit reached: %s (%d of %d). Upgrade the plan to add more", key, current, limit)
}

// Check is the rule itself: one new row is refused when the cap is positive
// and current already reaches it.
func Check(key string, limit, current int64) error {
	return CheckAdding(key, limit, current, 1)
}

// CheckAdding refuses adding rows when that would take current past a
// positive cap.
func CheckAdding(key string, limit, current, adding int64) error {
	if limit <= 0 || adding <= 0 || current+adding <= limit {
		return nil
	}
	return status.Error(codes.ResourceExhausted, Message(key, current, limit))
}

// ── internal calls ──

type internalKey struct{}

// Internal marks ctx as the service's own in-process work (a background
// job, a seeder, a migration), not a request a gateway forwarded: Enforce
// lets it through without limits and logs reason.
func Internal(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, internalKey{}, clean(reason))
}

// OutgoingInternal marks an outgoing call to another platform service as an
// internal one: caller is the calling service, reason says why (for example
// "menu.msvc.core", "task for an order").
func OutgoingInternal(ctx context.Context, caller, reason string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, InternalHeader, clean(caller)+": "+clean(reason))
}

// InternalCallsInterceptor marks every outgoing call of this service as
// internal (reason "service call"), except calls that already carry plan
// limits or an internal mark. Product cores and other services register it
// once at startup (gossiper.RegisterClientUnaryInterceptor); gateways, whose
// calls carry the limits, never do.
func InternalCallsInterceptor(caller string) grpc.UnaryClientInterceptor {
	value := clean(caller) + ": service call"
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		if len(md.Get(Header)) == 0 && len(md.Get(LegacyHeader)) == 0 && len(md.Get(InternalHeader)) == 0 {
			ctx = metadata.AppendToOutgoingContext(ctx, InternalHeader, value)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// AppendOutgoing attaches the plan limits JSON to an outgoing call; "{}"
// for a plan without caps. Gateways call it on the capped creates.
func AppendOutgoing(ctx context.Context, limitsJSON string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, Header, limitsJSON)
}

// clean keeps the marks printable ASCII and short: they travel in a plain
// gRPC header and end up in logs.
func clean(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unspecified"
	}
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 120 {
			break
		}
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// ── enforcement ──

// Option configures an Enforcer.
type Option func(*Enforcer)

// ReportMissing lets a call without limits through and logs a warning
// instead of refusing it: the first step of adopting the package.
func ReportMissing() Option {
	return func(e *Enforcer) { e.report, e.modeSet = true, true }
}

// RefuseMissing refuses a call without limits even when PLAN_LIMITS_MISSING
// says report.
func RefuseMissing() Option {
	return func(e *Enforcer) { e.report, e.modeSet = false, true }
}

// WithLogger sets the base logger (slog.Default otherwise); request fields
// such as trace_id are added from the context.
func WithLogger(l *slog.Logger) Option {
	return func(e *Enforcer) { e.logger = l }
}

// Enforcer applies the rules of the package doc. The zero value refuses a
// missing header unless PLAN_LIMITS_MISSING=report.
type Enforcer struct {
	report  bool
	modeSet bool
	logger  *slog.Logger

	envOnce sync.Once
	envMode bool
}

// New returns an Enforcer with the given options.
func New(opts ...Option) *Enforcer {
	e := &Enforcer{}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

var defaultEnforcer = &Enforcer{}

// Enforce is the default Enforcer's Enforce.
func Enforce(ctx context.Context, key string, current int64) error {
	return defaultEnforcer.Enforce(ctx, key, current)
}

// EnforceAdding is the default Enforcer's EnforceAdding.
func EnforceAdding(ctx context.Context, key string, current, adding int64) error {
	return defaultEnforcer.EnforceAdding(ctx, key, current, adding)
}

// EnforceCount is the default Enforcer's EnforceCount.
func EnforceCount(ctx context.Context, key string, count func() (int64, error)) error {
	return defaultEnforcer.EnforceCount(ctx, key, count)
}

// Enforce refuses one new row when the plan caps key and current already
// reaches the cap. See the package doc for calls without limits.
func (e *Enforcer) Enforce(ctx context.Context, key string, current int64) error {
	return e.EnforceAdding(ctx, key, current, 1)
}

// EnforceAdding is Enforce for adding several rows at once.
func (e *Enforcer) EnforceAdding(ctx context.Context, key string, current, adding int64) error {
	limits, err := e.limits(ctx, key)
	if err != nil || limits == nil {
		return err
	}
	limit, _ := limits.Limit(key)
	return CheckAdding(key, limit, current, adding)
}

// EnforceCount is Enforce with the current number counted lazily: count runs
// only when the plan caps key, so a plan without this cap costs no query. A
// failed count fails the create.
func (e *Enforcer) EnforceCount(ctx context.Context, key string, count func() (int64, error)) error {
	limits, err := e.limits(ctx, key)
	if err != nil || limits == nil {
		return err
	}
	limit, capped := limits.Limit(key)
	if !capped {
		return nil
	}
	if count == nil {
		return status.Error(codes.Internal, "failed to check the plan limit")
	}
	current, cerr := count()
	if cerr != nil {
		e.log(ctx).Error("plan limit count failed", slog.String("limit", key), slog.Any("error", cerr))
		return status.Error(codes.Internal, "failed to check the plan limit")
	}
	return CheckAdding(key, limit, current, 1)
}

// errMissing is what a refused call without limits gets.
var errMissing = status.Error(codes.Unavailable, UnknownPrefix+": the plan limits did not reach this service; try again in a minute")

// IsUnknown reports whether err is the refusal for missing limits.
func IsUnknown(err error) bool {
	s, ok := status.FromError(err)
	return ok && s.Code() == codes.Unavailable && strings.HasPrefix(s.Message(), UnknownPrefix)
}

// limits returns the limits to check against, or (nil, nil) when the call
// may go ahead without them, or (nil, err) when it is refused.
func (e *Enforcer) limits(ctx context.Context, key string) (Limits, error) {
	if l, ok := FromContext(ctx); ok {
		return l, nil
	}
	method, _ := grpc.Method(ctx)
	caller := ""
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		caller = p.Addr.String()
	}
	if reason, ok := ctx.Value(internalKey{}).(string); ok {
		e.log(ctx).Debug("plan limits not enforced: internal work",
			slog.String("limit", key), slog.String("reason", reason), slog.String("method", method))
		return nil, nil
	}
	md, inGRPC := metadata.FromIncomingContext(ctx)
	if inGRPC {
		if vals := md.Get(InternalHeader); len(vals) > 0 && vals[0] != "" {
			who, why, _ := strings.Cut(vals[0], ": ")
			e.log(ctx).Info("plan limits not enforced: internal call",
				slog.String("limit", key), slog.String("caller", clean(who)), slog.String("reason", clean(why)),
				slog.String("method", method), slog.String("peer", caller))
			return nil, nil
		}
	} else {
		e.log(ctx).Warn("plan limits not enforced: in-process work without planlimits.Internal; mark it",
			slog.String("limit", key))
		return nil, nil
	}
	if e.reportMissing() {
		e.log(ctx).Warn("plan limits missing on a capped create: allowed (report mode)",
			slog.String("limit", key), slog.String("method", method), slog.String("peer", caller))
		return nil, nil
	}
	e.log(ctx).Warn("plan limits missing on a capped create: refused",
		slog.String("limit", key), slog.String("method", method), slog.String("peer", caller))
	return nil, errMissing
}

func (e *Enforcer) reportMissing() bool {
	if e.modeSet {
		return e.report
	}
	e.envOnce.Do(func() {
		e.envMode = strings.EqualFold(strings.TrimSpace(os.Getenv(MissingEnv)), "report")
	})
	return e.envMode
}

func (e *Enforcer) log(ctx context.Context) *slog.Logger {
	return observability.LoggerFromContext(ctx, e.logger)
}
