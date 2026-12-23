package planlimits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

// servicesParse is the parser the product cores carry today (menu, goods,
// issues, plans, pages), kept here to prove Parse reads real documents the
// same way.
func servicesParse(raw string) (map[string]int64, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, false
	}
	out := make(map[string]int64, len(doc))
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
		var feats []struct {
			Key   string  `json:"key"`
			Value float64 `json:"value"`
		}
		if json.Unmarshal(f, &feats) == nil {
			for _, ft := range feats {
				if ft.Key != "" {
					out[ft.Key] = int64(ft.Value)
				}
			}
		}
	}
	return out, true
}

func TestParse_MatchesTheServicesOnRealDocuments(t *testing.T) {
	docs := []string{
		`{}`,
		`{"max_posts":3}`,
		`{"features":[{"key":"max_staff","label":"Сотрудники","value":3},{"key":"max_branches","label":"Филиалы","value":0}],"recommended":true}`,
		`{"features":[{"key":"max_staff","value":5}],"hidden":true,"max_links":2}`,
		`{"max_staff":10,"features":[{"key":"max_staff","value":2}]}`,
		`{"features":[{"key":"max_items","value":2.9},{"key":"","value":4},{"key":"max_badges","value":-1}]}`,
		`{"features":"not a list","max_links":1}`,
		`{"features":[{"key":"max_items","value":null}]}`,
	}
	for _, raw := range docs {
		got, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%s): %v", raw, err)
		}
		want, _ := servicesParse(raw)
		if !reflect.DeepEqual(map[string]int64(got), want) {
			t.Errorf("Parse(%s) = %v, the services read %v", raw, got, want)
		}
	}
}

func TestParse_SkipsFeaturesThatAreNotNumbers(t *testing.T) {
	got, err := Parse(`{"features":[{"key":"support","value":"priority"},{"key":"max_staff","value":5},{"key":"telegram","value":true}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["max_staff"] != 5 {
		t.Fatalf("got %v, want only max_staff=5", got)
	}
}

func TestParse_RejectsWhatIsNotAnObject(t *testing.T) {
	for _, raw := range []string{"", "not json", "[]", `"x"`, "3"} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) gave no error", raw)
		}
	}
}

func TestLimits_ZeroAndMissingAreNoCap(t *testing.T) {
	l := Limits{"max_staff": 3, "max_branches": 0, "max_badges": -1}
	if v, ok := l.Limit("max_staff"); !ok || v != 3 {
		t.Fatalf("max_staff = %d, %v", v, ok)
	}
	for _, key := range []string{"max_branches", "max_badges", "max_unknown"} {
		if _, ok := l.Limit(key); ok {
			t.Errorf("%s reads as capped", key)
		}
	}
}

func incoming(pairs ...string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(pairs...))
}

func TestFromContext(t *testing.T) {
	cases := []struct {
		name string
		ctx  context.Context
		want Limits
		ok   bool
	}{
		{"no metadata", context.Background(), nil, false},
		{"no header", incoming("user-agent", "x"), nil, false},
		{"header", incoming(Header, `{"max_staff":3}`), Limits{"max_staff": 3}, true},
		{"legacy header", incoming(LegacyHeader, `{"max_staff":4}`), Limits{"max_staff": 4}, true},
		{"header wins", incoming(Header, `{"max_staff":3}`, LegacyHeader, `{"max_staff":4}`), Limits{"max_staff": 3}, true},
		{"empty header falls back", incoming(Header, "", LegacyHeader, `{"max_staff":4}`), Limits{"max_staff": 4}, true},
		{"broken header", incoming(Header, `{"max_staff":`), nil, false},
		{"plan without caps", incoming(Header, `{}`), Limits{}, true},
	}
	for _, c := range cases {
		got, ok := FromContext(c.ctx)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, %v; want %v, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// The web client reads the key and the numbers out of the refusal.
var webClientPattern = regexp.MustCompile(`plan limit reached: (\w+) \((\d+) of (\d+)\)`)

func TestCheck_TextAndCode(t *testing.T) {
	if err := Check("max_staff", 3, 2); err != nil {
		t.Fatalf("under the cap: %v", err)
	}
	if err := Check("max_staff", 0, 100); err != nil {
		t.Fatalf("limit 0 is no cap: %v", err)
	}
	err := Check("max_staff", 3, 3)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("code = %v", status.Code(err))
	}
	msg := status.Convert(err).Message()
	if msg != "plan limit reached: max_staff (3 of 3). Upgrade the plan to add more" {
		t.Fatalf("message = %q", msg)
	}
	if m := webClientPattern.FindStringSubmatch(msg); m == nil || m[1] != "max_staff" || m[2] != "3" || m[3] != "3" {
		t.Fatalf("the web client cannot read %q", msg)
	}
	// Rows already over the cap stay; the next one is refused.
	if status.Code(Check("max_staff", 3, 7)) != codes.ResourceExhausted {
		t.Fatal("over the cap must refuse")
	}
}

func TestCheckAdding(t *testing.T) {
	if err := CheckAdding("max_items", 5, 3, 2); err != nil {
		t.Fatalf("3+2 of 5: %v", err)
	}
	if status.Code(CheckAdding("max_items", 5, 3, 3)) != codes.ResourceExhausted {
		t.Fatal("3+3 of 5 must refuse")
	}
	if err := CheckAdding("max_items", 5, 9, 0); err != nil {
		t.Fatalf("adding nothing: %v", err)
	}
}

// logSink records what an Enforcer logs.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func newSink() (*logSink, *slog.Logger) {
	s := &logSink{}
	return s, slog.New(slog.NewTextHandler(s, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestEnforce_WithTheHeader(t *testing.T) {
	sink, logger := newSink()
	e := New(RefuseMissing(), WithLogger(logger))
	ctx := incoming(Header, `{"features":[{"key":"max_staff","value":3}]}`)
	if err := e.Enforce(ctx, "max_staff", 2); err != nil {
		t.Fatalf("2 of 3: %v", err)
	}
	if status.Code(e.Enforce(ctx, "max_staff", 3)) != codes.ResourceExhausted {
		t.Fatal("3 of 3 must refuse")
	}
	if err := e.Enforce(ctx, "max_branches", 1000); err != nil {
		t.Fatalf("a key the plan does not cap: %v", err)
	}
	if err := e.Enforce(incoming(Header, `{}`), "max_staff", 1000); err != nil {
		t.Fatalf("a plan without caps: %v", err)
	}
	if sink.String() != "" {
		t.Fatalf("a call with limits logs nothing, got %q", sink.String())
	}
}

func TestEnforce_RefusesAGRPCCallWithoutLimits(t *testing.T) {
	sink, logger := newSink()
	e := New(RefuseMissing(), WithLogger(logger))
	err := e.Enforce(incoming("user-agent", "grpc-go"), "max_staff", 0)
	if status.Code(err) != codes.Unavailable || !IsUnknown(err) {
		t.Fatalf("got %v, want the plan_limits_unknown refusal", err)
	}
	if !strings.HasPrefix(status.Convert(err).Message(), UnknownPrefix) {
		t.Fatalf("message = %q", status.Convert(err).Message())
	}
	if !strings.Contains(sink.String(), "refused") || !strings.Contains(sink.String(), "limit=max_staff") {
		t.Fatalf("the refusal is not logged: %q", sink.String())
	}
	// A broken header is no header.
	if !IsUnknown(e.Enforce(incoming(Header, "{broken"), "max_staff", 0)) {
		t.Fatal("a broken header must be refused like a missing one")
	}
}

func TestIsUnknown_OnlyMatchesTheRefusal(t *testing.T) {
	for _, err := range []error{
		nil,
		errors.New(UnknownPrefix),
		status.Error(codes.Unavailable, "connection refused"),
		status.Error(codes.FailedPrecondition, UnknownPrefix+": x"),
	} {
		if IsUnknown(err) {
			t.Errorf("IsUnknown(%v) = true", err)
		}
	}
}

func TestEnforce_InternalWorkIsLetThroughAndLogged(t *testing.T) {
	sink, logger := newSink()
	e := New(RefuseMissing(), WithLogger(logger))
	ctx := Internal(incoming("user-agent", "grpc-go"), "nightly import")
	if err := e.Enforce(ctx, "max_staff", 1000); err != nil {
		t.Fatalf("internal work: %v", err)
	}
	out := sink.String()
	if !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, `reason="nightly import"`) {
		t.Fatalf("internal work is not logged: %q", out)
	}
}

func TestEnforce_InternalCallFromAnotherServiceIsLetThroughAndLogged(t *testing.T) {
	sink, logger := newSink()
	e := New(RefuseMissing(), WithLogger(logger))
	ctx := incoming(InternalHeader, "menu.msvc.core: task for an order")
	if err := e.Enforce(ctx, "max_tasks", 1000); err != nil {
		t.Fatalf("internal call: %v", err)
	}
	out := sink.String()
	for _, want := range []string{"level=INFO", "caller=menu.msvc.core", `reason="task for an order"`, "limit=max_tasks"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log %q lacks %q", out, want)
		}
	}
}

func TestEnforce_LimitsWinOverAnInternalMark(t *testing.T) {
	e := New(RefuseMissing())
	ctx := incoming(Header, `{"max_staff":3}`, InternalHeader, "svc: reason")
	if status.Code(e.Enforce(ctx, "max_staff", 3)) != codes.ResourceExhausted {
		t.Fatal("a call with limits must be held to them even when marked internal")
	}
	ctx = Internal(incoming(Header, `{"max_staff":3}`), "job")
	if status.Code(e.Enforce(ctx, "max_staff", 3)) != codes.ResourceExhausted {
		t.Fatal("limits must win over Internal too")
	}
}

func TestEnforce_InProcessWorkIsLetThroughWithAWarning(t *testing.T) {
	sink, logger := newSink()
	e := New(RefuseMissing(), WithLogger(logger))
	if err := e.Enforce(context.Background(), "max_staff", 1000); err != nil {
		t.Fatalf("in-process work: %v", err)
	}
	if !strings.Contains(sink.String(), "level=WARN") || !strings.Contains(sink.String(), "mark it") {
		t.Fatalf("unmarked in-process work is not warned about: %q", sink.String())
	}
}

func TestEnforce_ReportMissing(t *testing.T) {
	sink, logger := newSink()
	e := New(ReportMissing(), WithLogger(logger))
	if err := e.Enforce(incoming("user-agent", "grpc-go"), "max_staff", 1000); err != nil {
		t.Fatalf("report mode refused: %v", err)
	}
	if !strings.Contains(sink.String(), "report mode") {
		t.Fatalf("report mode does not log: %q", sink.String())
	}
	// Report mode does not weaken real limits.
	if status.Code(e.Enforce(incoming(Header, `{"max_staff":3}`), "max_staff", 3)) != codes.ResourceExhausted {
		t.Fatal("report mode must still enforce the limits a call carries")
	}
}

func TestEnforce_EnvironmentTurnsRefusalsIntoReports(t *testing.T) {
	t.Setenv(MissingEnv, " Report ")
	ctx := incoming("user-agent", "grpc-go")
	if err := New().Enforce(ctx, "max_staff", 1000); err != nil {
		t.Fatalf("PLAN_LIMITS_MISSING=report must allow: %v", err)
	}
	if !IsUnknown(New(RefuseMissing()).Enforce(ctx, "max_staff", 1000)) {
		t.Fatal("RefuseMissing must win over the environment")
	}
	t.Setenv(MissingEnv, "")
	if !IsUnknown(New().Enforce(ctx, "max_staff", 1000)) {
		t.Fatal("without the variable a missing header is refused")
	}
	var zero Enforcer
	if !IsUnknown(zero.Enforce(ctx, "max_staff", 1000)) {
		t.Fatal("the zero Enforcer must refuse")
	}
}

func TestEnforceAdding(t *testing.T) {
	ctx := incoming(Header, `{"max_items":5}`)
	if err := EnforceAdding(ctx, "max_items", 3, 2); err != nil {
		t.Fatalf("3+2 of 5: %v", err)
	}
	if status.Code(EnforceAdding(ctx, "max_items", 3, 3)) != codes.ResourceExhausted {
		t.Fatal("3+3 of 5 must refuse")
	}
	if status.Code(Enforce(ctx, "max_items", 5)) != codes.ResourceExhausted {
		t.Fatal("package Enforce must refuse at the cap")
	}
}

func TestEnforceCount_CountsOnlyWhenCapped(t *testing.T) {
	calls := 0
	count := func(n int64, err error) func() (int64, error) {
		return func() (int64, error) { calls++; return n, err }
	}
	e := New(RefuseMissing())

	for _, raw := range []string{`{}`, `{"max_staff":0}`, `{"max_other":3}`} {
		if err := e.EnforceCount(incoming(Header, raw), "max_staff", count(100, nil)); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	if calls != 0 {
		t.Fatalf("count ran %d times without a cap", calls)
	}

	capped := incoming(Header, `{"max_staff":3}`)
	if err := e.EnforceCount(capped, "max_staff", count(2, nil)); err != nil || calls != 1 {
		t.Fatalf("2 of 3: err %v, calls %d", err, calls)
	}
	if status.Code(EnforceCount(capped, "max_staff", count(3, nil))) != codes.ResourceExhausted {
		t.Fatal("3 of 3 must refuse")
	}
	err := e.EnforceCount(capped, "max_staff", count(0, errors.New("db down")))
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != "failed to check the plan limit" {
		t.Fatalf("failed count: %v", err)
	}
	if status.Code(e.EnforceCount(capped, "max_staff", nil)) != codes.Internal {
		t.Fatal("a nil count with a cap must fail")
	}

	calls = 0
	if !IsUnknown(e.EnforceCount(incoming("user-agent", "grpc-go"), "max_staff", count(0, nil))) || calls != 0 {
		t.Fatal("a missing header must be refused before counting")
	}
	if err := e.EnforceCount(Internal(context.Background(), "job"), "max_staff", count(0, nil)); err != nil || calls != 0 {
		t.Fatalf("internal work must not count: err %v, calls %d", err, calls)
	}
}

func TestOutgoingMarks(t *testing.T) {
	ctx := OutgoingInternal(context.Background(), "menu.msvc.core", "task for an order")
	md, _ := metadata.FromOutgoingContext(ctx)
	if got := md.Get(InternalHeader); len(got) != 1 || got[0] != "menu.msvc.core: task for an order" {
		t.Fatalf("internal mark = %v", got)
	}
	ctx = AppendOutgoing(context.Background(), `{"max_staff":3}`)
	md, _ = metadata.FromOutgoingContext(ctx)
	if got := md.Get(Header); len(got) != 1 || got[0] != `{"max_staff":3}` {
		t.Fatalf("limits header = %v", got)
	}
}

func TestClean(t *testing.T) {
	cases := map[string]string{
		"":                       "unspecified",
		"   ":                    "unspecified",
		" menu.msvc.core ":       "menu.msvc.core",
		"задача":                 "??????",
		"line\nbreak":            "line?break",
		strings.Repeat("a", 500): strings.Repeat("a", 120),
	}
	for in, want := range cases {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInternalCallsInterceptor(t *testing.T) {
	icpt := InternalCallsInterceptor("menu.msvc.core")
	sent := func(ctx context.Context) metadata.MD {
		var md metadata.MD
		err := icpt(ctx, "/x.Svc/Create", nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			md, _ = metadata.FromOutgoingContext(ctx)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	if got := sent(context.Background()).Get(InternalHeader); len(got) != 1 || got[0] != "menu.msvc.core: service call" {
		t.Fatalf("plain call mark = %v", got)
	}
	withLimits := AppendOutgoing(context.Background(), `{}`)
	if got := sent(withLimits).Get(InternalHeader); len(got) != 0 {
		t.Fatalf("a call with limits got marked: %v", got)
	}
	marked := OutgoingInternal(context.Background(), "menu.msvc.core", "task for an order")
	if got := sent(marked).Get(InternalHeader); len(got) != 1 || got[0] != "menu.msvc.core: task for an order" {
		t.Fatalf("an explicit mark was changed: %v", got)
	}
}

// ── over a real gRPC connection ──

type coreServer struct{ e *Enforcer }

var coreDesc = grpc.ServiceDesc{
	ServiceName: "gossiper.planlimitstest.Core",
	HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "CreateStaff",
		Handler: func(srv any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			in := new(emptypb.Empty)
			if err := dec(in); err != nil {
				return nil, err
			}
			// The tenant already has three staff members.
			if err := srv.(*coreServer).e.Enforce(ctx, "max_staff", 3); err != nil {
				return nil, err
			}
			return in, nil
		},
	}},
}

func TestEnforce_OverGRPC(t *testing.T) {
	sink, logger := newSink()
	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	server.RegisterService(&coreDesc, &coreServer{e: New(RefuseMissing(), WithLogger(logger))})
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	dial := func(opts ...grpc.DialOption) *grpc.ClientConn {
		opts = append(opts,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
		conn, err := grpc.NewClient("passthrough:///bufnet", opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	call := func(conn *grpc.ClientConn, ctx context.Context) error {
		return conn.Invoke(ctx, "/gossiper.planlimitstest.Core/CreateStaff", &emptypb.Empty{}, &emptypb.Empty{})
	}

	gateway := dial()
	if err := call(gateway, AppendOutgoing(context.Background(), `{"features":[{"key":"max_staff","label":"Сотрудники","value":5}]}`)); err != nil {
		t.Fatalf("3 of 5 with non-ASCII labels: %v", err)
	}
	err := call(gateway, AppendOutgoing(context.Background(), `{"max_staff":3}`))
	if status.Code(err) != codes.ResourceExhausted || !webClientPattern.MatchString(status.Convert(err).Message()) {
		t.Fatalf("3 of 3: %v", err)
	}
	if err := call(gateway, context.Background()); !IsUnknown(err) {
		t.Fatalf("no limits, no mark: %v, want the plan_limits_unknown refusal", err)
	}

	service := dial(grpc.WithChainUnaryInterceptor(InternalCallsInterceptor("issues.msvc.core")))
	if err := call(service, context.Background()); err != nil {
		t.Fatalf("a marked service call: %v", err)
	}
	if !strings.Contains(sink.String(), "caller=issues.msvc.core") || !strings.Contains(sink.String(), "method=/gossiper.planlimitstest.Core/CreateStaff") {
		t.Fatalf("the exemption is not logged with caller and method: %q", sink.String())
	}
	if err := call(service, AppendOutgoing(context.Background(), `{"max_staff":3}`)); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("limits on a service call still count: %v", err)
	}
}
