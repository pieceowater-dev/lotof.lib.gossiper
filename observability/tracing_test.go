package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// logLines decodes the JSON lines in buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not a JSON line: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func recordingTracer() (trace.Tracer, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	tp := tracesdk.NewTracerProvider(tracesdk.WithSpanProcessor(rec))
	return tp.Tracer("test"), rec
}

func TestContextHandler_AddsCorrelationFieldsOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewLogHandler(&buf, LogOptions{Format: LogFormatJSON}))
	tracer, _ := recordingTracer()

	ctx := WithRequestData(context.Background(), "req-12345678", "ns_acme", "")
	ctx, span := tracer.Start(ctx, "op")
	defer span.End()

	logger.InfoContext(ctx, "with context")
	LoggerFromContext(ctx, logger).InfoContext(ctx, "from context and with context")
	logger.InfoContext(ctx, "explicit", slog.String(LogKeyRequestID, "own-id-123"))
	logger.Info("without context")

	// Duplicate keys are invisible after decoding; count them in the raw text.
	raw := strings.Split(strings.TrimSpace(buf.String()), "\n")
	for i, line := range raw[:3] {
		for _, key := range []string{`"request_id"`, `"trace_id"`, `"span_id"`, `"tenant"`} {
			if n := strings.Count(line, key); n != 1 {
				t.Errorf("line %d has %s %d times, want once: %s", i, key, n, line)
			}
		}
	}

	lines := logLines(t, &buf)
	if lines[0]["request_id"] != "req-12345678" || lines[0]["tenant"] != "ns_acme" {
		t.Errorf("context fields missing: %v", lines[0])
	}
	if lines[0]["trace_id"] != span.SpanContext().TraceID().String() {
		t.Errorf("trace_id = %v, want the span's", lines[0]["trace_id"])
	}
	if lines[2]["request_id"] != "own-id-123" {
		t.Errorf("a field the record sets must win, got %v", lines[2]["request_id"])
	}
	if _, ok := lines[3]["request_id"]; ok {
		t.Errorf("a line logged without a context has no request to name: %v", lines[3])
	}
}

func TestContextHandler_StaysUnderMasking(t *testing.T) {
	h := NewLogHandler(&bytes.Buffer{}, LogOptions{})
	if !IsMaskingHandler(h) {
		t.Fatal("NewLogHandler must still be recognised as masking (appkit relies on it)")
	}
	if !IsMaskingHandler(NewContextHandler(NewMaskingHandler(slog.NewJSONHandler(&bytes.Buffer{}, nil)))) {
		t.Fatal("a masking handler under a context handler must be recognised")
	}
	if c := NewContextHandler(h); NewContextHandler(c) != c {
		t.Fatal("wrapping a context handler twice must return it unchanged")
	}
}

func TestValidRequestID(t *testing.T) {
	for _, ok := range []string{
		"1ea5e4e7-a390-4855-9a3e-6b1f96e3625e", "0123456789abcdef", "01JH5ZB3Q7X9V2K8M4N6P0R1ST", "web:abc_def.123",
	} {
		if ValidRequestID(ok) != ok {
			t.Errorf("%q must be accepted", ok)
		}
	}
	for _, bad := range []string{
		"", "short", strings.Repeat("a", 129), "has space 12345", `quote"12345678`, "new\nline12345", "кириллица123",
	} {
		if ValidRequestID(bad) != "" {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestFiberMiddleware_RequestIDLatencyClientAndRoute(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tracer, rec := recordingTracer()

	app := fiber.New()
	app.Use(FiberMiddleware(logger, tracer))
	app.Post("/orders/:id", func(c *fiber.Ctx) error { return c.SendStatus(http.StatusNoContent) })

	do := func(reqID, xff string) *http.Response {
		req := httptest.NewRequest(http.MethodPost, "/orders/42", nil)
		if reqID != "" {
			req.Header.Set("X-Request-ID", reqID)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	good := "1ea5e4e7-a390-4855-9a3e-6b1f96e3625e"
	if got := do(good, "203.0.113.7, 10.0.1.115").Header.Get("X-Request-ID"); got != good {
		t.Errorf("a valid caller ID must be kept, got %q", got)
	}
	bad := `x" onload="alert(1)`
	if got := do(bad, "1.2.3.4, 198.51.100.9").Header.Get("X-Request-ID"); got == bad || ValidRequestID(got) == "" {
		t.Errorf("an invalid caller ID must be replaced by a fresh one, got %q", got)
	}

	lines := logLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d: %s", len(lines), buf.String())
	}
	if lines[0]["route"] != "/orders/:id" {
		t.Errorf("route = %v, want the matched route", lines[0]["route"])
	}
	if ms, ok := lines[0]["latency_ms"].(float64); !ok || ms < 0 || ms > 1000 {
		t.Errorf("latency_ms must be milliseconds, got %v", lines[0]["latency_ms"])
	}

	spans := rec.Ended()
	if len(spans) != 2 {
		t.Fatalf("want 2 spans, got %d", len(spans))
	}
	if spans[0].Name() != "POST /orders/:id" {
		t.Errorf("span name = %q, want the matched route", spans[0].Name())
	}
	var spanReqID string
	for _, a := range spans[0].Attributes() {
		if string(a.Key) == SpanAttrRequestID {
			spanReqID = a.Value.AsString()
		}
	}
	if spanReqID != good {
		t.Errorf("span request.id = %q, want %q", spanReqID, good)
	}
}

// TestFiberMiddleware_LogsTheVisitorBehindTheProxy runs a real listener: the
// peer is then 127.0.0.1, a proxy inside the network as far as httpx.ClientIP
// is concerned, so the last X-Forwarded-For entry (what the load balancer
// appended) is the visitor and the earlier, client-written one is ignored.
func TestFiberMiddleware_LogsTheVisitorBehindTheProxy(t *testing.T) {
	var buf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tracer, _ := recordingTracer()

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Use(FiberMiddleware(logger, tracer))
	app.Get("/ping", func(c *fiber.Ctx) error { return c.SendString("pong") })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.Shutdown() }()

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/ping", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	lines := logLines(t, buf.Bytes())
	if len(lines) != 1 || lines[0]["remote_ip"] != "203.0.113.7" {
		t.Fatalf("remote_ip must be the visitor the proxy saw, got %s", buf.Bytes().String())
	}
}

// syncBuffer is a bytes.Buffer safe for the server goroutine to write while
// the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() *bytes.Buffer {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.NewBuffer(append([]byte(nil), b.buf.Bytes()...))
}

func TestGRPCServerInterceptor_FaultsAreErrorsRefusalsAreNot(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tracer, rec := recordingTracer()
	intercept := GRPCServerInterceptor(logger, tracer)
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.V1/Get"}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"x-request-id", "0123456789abcdef", "namespace", "ns_acme"))
	for _, code := range []grpccodes.Code{grpccodes.NotFound, grpccodes.Internal} {
		_, _ = intercept(ctx, nil, info, func(context.Context, any) (any, error) {
			return nil, status.Error(code, "boom")
		})
	}

	lines := logLines(t, &buf)
	if lines[0]["level"] != "INFO" || lines[0]["grpc_code"] != "NotFound" || lines[0]["error"] == nil {
		t.Errorf("NotFound is a normal outcome, logged at INFO with its error: %v", lines[0])
	}
	if lines[1]["level"] != "ERROR" || lines[1]["msg"] != "grpc request failed" {
		t.Errorf("Internal is a server fault, logged at ERROR: %v", lines[1])
	}
	for _, l := range lines {
		if l["request_id"] != "0123456789abcdef" || l["tenant"] != "ns_acme" {
			t.Errorf("the caller's request ID and namespace must be in the line: %v", l)
		}
		if _, ok := l["latency_ms"].(float64); !ok {
			t.Errorf("latency_ms missing: %v", l)
		}
	}
	spans := rec.Ended()
	if spans[0].Status().Code == codes.Error {
		t.Error("a NotFound span must not be marked failed")
	}
	if spans[1].Status().Code != codes.Error {
		t.Error("an Internal span must be marked failed")
	}
}

func TestGRPCClientInterceptor_LevelsByOutcome(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	tracer, _ := recordingTracer()
	intercept := GRPCClientInterceptor(logger, tracer)

	call := func(err error) {
		_ = intercept(context.Background(), "/svc.V1/Get", nil, nil, nil,
			func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return err })
	}
	call(nil)
	call(status.Error(grpccodes.PermissionDenied, "not staff"))
	call(status.Error(grpccodes.Unavailable, "down"))

	lines := logLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("a successful call is DEBUG only; want 2 lines at INFO, got %d: %s", len(lines), buf.String())
	}
	if lines[0]["level"] != "WARN" || lines[1]["level"] != "ERROR" {
		t.Errorf("PermissionDenied → WARN, Unavailable → ERROR; got %v, %v", lines[0]["level"], lines[1]["level"])
	}
}

func TestStartBackground(t *testing.T) {
	tracer, rec := recordingTracer()
	restore := setGlobalTracerProvider(t, rec)
	defer restore()

	parentCtx, parent := tracer.Start(context.Background(), "request")
	ctx, end := StartBackground(parentCtx, "job cleanup")
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() || sc.TraceID() == parent.SpanContext().TraceID() {
		t.Fatal("background work must start its own trace")
	}
	if ValidRequestID(RequestID(ctx)) == "" {
		t.Fatalf("background work must get a request ID, got %q", RequestID(ctx))
	}
	end(errors.New("could not notify owner@example.com"))
	parent.End()

	var job tracesdk.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "job cleanup" {
			job = s
		}
	}
	if job == nil {
		t.Fatal("the background span was not recorded")
	}
	if len(job.Links()) != 1 || job.Links()[0].SpanContext.SpanID() != parent.SpanContext().SpanID() {
		t.Error("the background span must link to the span that started it")
	}
	if job.Status().Code != codes.Error || strings.Contains(job.Status().Description, "owner@example.com") {
		t.Errorf("the error must mark the span failed with the address masked, got %+v", job.Status())
	}
}

func TestInit_ParentBasedSampling(t *testing.T) {
	_, tracer, shutdown, err := Init(context.Background(), Config{ServiceName: "t", SampleRatio: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	_, root := tracer.Start(context.Background(), "root")
	if root.SpanContext().IsSampled() {
		t.Error("with ratio 0 a trace that starts here is not sampled")
	}
	root.End()

	remote := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	_, child := tracer.Start(trace.ContextWithRemoteSpanContext(context.Background(), remote), "child")
	if !child.SpanContext().IsSampled() {
		t.Error("a call whose caller sampled it must be sampled too, or the trace breaks")
	}
	child.End()
}

func TestInit_ExportsToBasePathWithHeadersFromEnv(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotScope string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotScope = r.URL.Path, r.Header.Get("X-Scope")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-scope=lota")

	_, tracer, shutdown, err := Init(context.Background(), Config{
		ServiceName: "t", SampleRatio: 1, OtlpEndpoint: srv.URL + "/otlp/",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tracer.Start(context.Background(), "op")
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/otlp/v1/traces" {
		t.Errorf("path = %q, want the base path plus /v1/traces", gotPath)
	}
	if gotScope != "lota" {
		t.Errorf("header from OTEL_EXPORTER_OTLP_HEADERS missing, got %q", gotScope)
	}
}

func TestOtlpOptions(t *testing.T) {
	for _, endpoint := range []string{"collector:4318", "http://collector:4318", "https://otlp.example.com/otlp", "https://x/v1/traces"} {
		if otlpOptions(endpoint) == nil {
			t.Errorf("%q must export", endpoint)
		}
	}
	for _, endpoint := range []string{"", "  ", "ftp://x", "http://", "collector:4318/path"} {
		if otlpOptions(endpoint) != nil {
			t.Errorf("%q must not export", endpoint)
		}
	}
}

// setGlobalTracerProvider points otel's global provider (StartBackground's)
// at rec for one test and returns the restore function.
func setGlobalTracerProvider(t *testing.T, rec *tracetest.SpanRecorder) func() {
	t.Helper()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tracesdk.NewTracerProvider(tracesdk.WithSpanProcessor(rec)))
	return func() { otel.SetTracerProvider(prev) }
}
