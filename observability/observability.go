package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/httpx"
)

// instrumentationName names the tracer of StartBackground.
const instrumentationName = "github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"

// SpanAttrRequestID is the span attribute holding the request ID, so a
// request ID from a log line or a user's error message finds its trace.
const SpanAttrRequestID = "request.id"

// Config controls how observability is initialised.
type Config struct {
	ServiceName  string
	Environment  string
	OtlpEndpoint string
	SampleRatio  float64
	LogLevel     slog.Level
	// LogFormat is LogFormatJSON or LogFormatText. Empty means LogFormatFor
	// (LOG_FORMAT, else text in development and JSON everywhere else).
	LogFormat string
	// KeepPII switches off the e-mail and phone masking of the logger. It is
	// honoured only when Environment is a development value (IsDevelopment).
	KeepPII bool
}

type ctxKey string

const (
	ctxKeyRequestID ctxKey = "request-id"
	ctxKeyTenant    ctxKey = "tenant"
	ctxKeyUser      ctxKey = "user"
)

// Init sets up the tracer provider and the structured logger, and makes the
// logger slog's default. The logger writes JSON lines to stdout (text in
// development, see Config.LogFormat) and masks e-mail addresses and phone
// numbers in messages and string attributes (see MaskPII).
// Returns logger, tracer, shutdown func, and any init error.
// On error the caller should fall back to slog.Default() and a noop tracer.
//
// Spans are exported over OTLP/HTTP only when cfg.OtlpEndpoint is set. With
// an empty endpoint the tracer provider still assigns trace/span IDs (so
// logs stay correlatable and trace context still propagates between
// services), it just doesn't ship spans anywhere -- instead of retrying a
// collector that isn't there and logging an export error every few seconds.
// The endpoint is host:port or http://host:port for a collector in the
// cluster (plain HTTP), or https://host[/base] for a hosted backend (TLS;
// /v1/traces is added to the base path). An API key for the backend goes in
// OTEL_EXPORTER_OTLP_HEADERS ("authorization=Basic ..."), which the exporter
// reads itself.
//
// Sampling follows the caller: a request whose caller sampled it is sampled
// here too, so a trace is either whole or absent; cfg.SampleRatio decides
// only for traces that start here.
func Init(ctx context.Context, cfg Config) (*slog.Logger, trace.Tracer, func(context.Context) error, error) {
	res, err := resource.Merge(
		resource.Default(),
		resource.NewSchemaless(
			attribute.String("service.name", cfg.ServiceName),
			attribute.String("environment", cfg.Environment),
		),
	)
	if err != nil {
		return nil, nil, nil, err
	}

	tpOpts := []tracesdk.TracerProviderOption{
		tracesdk.WithSampler(tracesdk.ParentBased(tracesdk.TraceIDRatioBased(cfg.SampleRatio))),
		tracesdk.WithResource(res),
	}
	if exporterOpts := otlpOptions(cfg.OtlpEndpoint); exporterOpts != nil {
		exporter, err := otlptracehttp.New(ctx, exporterOpts...)
		if err != nil {
			return nil, nil, nil, err
		}
		tpOpts = append(tpOpts, tracesdk.WithBatcher(exporter))
	}

	tp := tracesdk.NewTracerProvider(tpOpts...)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	format := cfg.LogFormat
	if format == "" {
		format = LogFormatFor(cfg.Environment)
	}
	logger := slog.New(NewLogHandler(os.Stdout, LogOptions{
		Format:    format,
		Level:     cfg.LogLevel,
		AddSource: true,
		KeepPII:   cfg.KeepPII && IsDevelopment(cfg.Environment),
	})).With("service", cfg.ServiceName, "environment", cfg.Environment)

	slog.SetDefault(logger)

	shutdown := func(ctx context.Context) error { return tp.Shutdown(ctx) }
	return logger, tp.Tracer(cfg.ServiceName), shutdown, nil
}

// NewRequestID returns a fresh correlation ID for a request that arrived
// without one. Four gateways had grown the same time-plus-math/rand version
// of this (audit F1/I2); the value ends up in logs that get correlated
// across services, so collisions matter and a predictable generator is not
// worth keeping. If the system has no entropy to give, a timestamp is still
// better than an empty ID.
func NewRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

// RequestID extracts the request ID from context.
func RequestID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyRequestID).(string); ok {
		return v
	}
	return ""
}

// WithRequestData attaches request-scoped fields (requestID, tenant, user) to context.
func WithRequestData(ctx context.Context, requestID, tenant, user string) context.Context {
	ctx = context.WithValue(ctx, ctxKeyRequestID, requestID)
	if tenant != "" {
		ctx = context.WithValue(ctx, ctxKeyTenant, tenant)
	}
	if user != "" {
		ctx = context.WithValue(ctx, ctxKeyUser, user)
	}
	return ctx
}

// LoggerFromContext enriches the base logger with request_id, trace_id, span_id, tenant, user
// from context — giving every log line full tracing context.
func LoggerFromContext(ctx context.Context, base *slog.Logger) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	if ctx == nil {
		return base
	}
	fields := correlationAttrs(ctx)
	if len(fields) == 0 {
		return base
	}
	attrs := make([]any, len(fields))
	for i, a := range fields {
		attrs[i] = a
	}
	return base.With(attrs...)
}

// StartBackground opens a trace for work no request started: a scheduled
// job, a warmup pass, a queue consumer, a goroutine that outlives its
// request. The returned context carries a fresh request ID and a root span
// named name (linked to the span ctx carried, if any), so the lines the work
// logs with this context (slog.InfoContext, LoggerFromContext) and the gRPC
// calls it makes share one ID. Call end with the work's error, or nil, when
// it is done; the error text is masked (MaskPII) before it reaches the span.
func StartBackground(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, func(error)) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqID := NewRequestID()
	opts := []trace.SpanStartOption{
		trace.WithNewRoot(),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(append(attrs, attribute.String(SpanAttrRequestID, reqID))...),
	}
	if parent := trace.SpanContextFromContext(ctx); parent.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: parent}))
	}
	ctx = WithRequestData(ctx, reqID, "", "")
	ctx, span := otel.Tracer(instrumentationName).Start(ctx, name, opts...)
	return ctx, func(err error) {
		if err != nil {
			recordError(span, err)
		}
		span.End()
	}
}

// recordError marks span failed with err's text masked by MaskPII: spans can
// leave the cluster for a tracing backend, logs-grade data only.
func recordError(span trace.Span, err error) {
	msg := MaskPII(err.Error())
	span.RecordError(errors.New(msg))
	span.SetStatus(codes.Error, msg)
}

// maxRequestIDLen bounds a request ID taken from a caller.
const maxRequestIDLen = 128

// ValidRequestID returns id when it can serve as a request ID taken from a
// caller -- 8 to 128 letters, digits, '-', '_', '.' or ':' (UUIDs, hex IDs,
// ULIDs) -- and "" otherwise. A caller's header lands in every log line of
// the request; anything else (long junk, spaces, quotes) gets a fresh ID.
func ValidRequestID(id string) string {
	if len(id) < 8 || len(id) > maxRequestIDLen {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == ':':
		default:
			return ""
		}
	}
	return id
}

// durationMS is d in milliseconds with microsecond precision, for the
// latency_ms field (slog.Duration would write nanoseconds).
func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

// grpcServerFault reports whether a gRPC status code means the server failed
// (worth an ERROR line and a failed span), as opposed to a refusal or a
// missing record that is a normal outcome of the call.
func grpcServerFault(code grpccodes.Code) bool {
	switch code {
	case grpccodes.Unknown, grpccodes.DeadlineExceeded, grpccodes.Unimplemented,
		grpccodes.Internal, grpccodes.Unavailable, grpccodes.DataLoss:
		return true
	}
	return false
}

// WithOutgoingMetadata injects request-id and OTel trace headers into outgoing gRPC metadata.
// Call this before every outgoing gRPC call so downstream services can correlate logs.
func WithOutgoingMetadata(ctx context.Context) context.Context {
	reqID := RequestID(ctx)
	if reqID == "" {
		reqID = uuid.NewString()
		ctx = WithRequestData(ctx, reqID, "", "")
	}

	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set("x-request-id", reqID)

	carrier := metadataCarrier(md)
	otel.GetTextMapPropagator().Inject(ctx, carrier)

	return metadata.NewOutgoingContext(ctx, md)
}

// FiberMiddleware instruments all incoming HTTP requests:
// - takes the caller's X-Request-ID (or X-Correlation-ID) when it is a
//   valid ID (ValidRequestID), otherwise generates one, and returns it in
//   the X-Request-ID response header
// - propagates OTel trace context from headers
// - creates a server span for the request, named after the matched route
// - logs completion (or failure) with full tracing fields, the latency in
//   milliseconds and the client's address (httpx.ClientIP: the visitor behind
//   the load balancer, the same address rate limits count)
//
// Successful health probes (see isHTTPHealthProbe) skip all of the above.
func FiberMiddleware(logger *slog.Logger, tracer trace.Tracer) func(c *fiber.Ctx) error {
	return func(c *fiber.Ctx) error {
		start := time.Now()
		ctx := c.UserContext()
		if ctx == nil {
			ctx = context.Background()
		}

		if isHTTPHealthProbe(c) {
			err := c.Next()
			if status := c.Response().StatusCode(); err != nil || status >= 400 {
				args := []any{slog.String("route", c.Path()), slog.Int("status", status)}
				if err != nil {
					args = append(args, slog.String("error", err.Error()))
				}
				LoggerFromContext(ctx, logger).Warn("health probe failed", args...)
			}
			return err
		}

		// Fiber's header strings point into fasthttp's request buffer, which
		// the next request on the connection overwrites. Everything that can
		// outlive this request (the context, span attributes, baggage) gets a
		// copy, or a goroutine or the span exporter later reads someone
		// else's bytes.
		headers := c.GetReqHeaders()
		carrier := make(mapCarrier, len(headers))
		for k, values := range headers {
			if len(values) > 0 {
				carrier[strings.ToLower(k)] = strings.Clone(values[0])
			}
		}

		ctx = otel.GetTextMapPropagator().Extract(ctx, carrier)

		reqID := ValidRequestID(firstNonEmpty(
			carrier.Get("x-request-id"),
			carrier.Get("x-correlation-id"),
		))
		if reqID == "" {
			reqID = uuid.NewString()
		}

		// The user field is left empty on purpose: at this point the request
		// is not authenticated yet, and the only thing available is the raw
		// Authorization header -- a credential that must never reach logs.
		ctx = WithRequestData(ctx, reqID, logField(carrier.Get("namespace")), "")
		ctx = WithOutgoingMetadata(ctx)

		// The route is known only after routing; the span is renamed below.
		ctx, span := tracer.Start(ctx, c.Method()+" "+strings.Clone(c.Path()),
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String(SpanAttrRequestID, reqID)),
		)
		defer span.End()

		c.SetUserContext(ctx)
		c.Set("X-Request-ID", reqID)

		err := c.Next()

		log := LoggerFromContext(ctx, logger)
		httpStatus := c.Response().StatusCode()
		route := c.Route().Path
		span.SetName(c.Method() + " " + route)
		span.SetAttributes(
			attribute.String("http.method", c.Method()),
			attribute.String("http.route", route),
			attribute.Int("http.status_code", httpStatus),
		)
		fields := []any{
			slog.String("method", c.Method()),
			slog.String("route", route),
			slog.Int("status", httpStatus),
			slog.Float64("latency_ms", durationMS(time.Since(start))),
			slog.String("remote_ip", httpx.ClientIP(c)),
		}

		if err != nil {
			recordError(span, err)
			log.Error("http request failed", append(fields, slog.String("error", err.Error()))...)
			return err
		}
		if httpStatus >= 500 {
			span.SetStatus(codes.Error, strconv.Itoa(httpStatus))
		}
		log.Info("http request completed", fields...)
		return nil
	}
}

// maxLogFieldLen bounds a caller-supplied value copied into every log line.
const maxLogFieldLen = 128

// logField trims a caller-supplied header value for logs.
func logField(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > maxLogFieldLen {
		v = v[:maxLogFieldLen]
	}
	return v
}

// GRPCServerInterceptor adds tracing, structured logging, and request_id propagation
// to every incoming gRPC unary call. Use as grpc.UnaryInterceptor on the server.
// The caller's x-request-id (when valid, see ValidRequestID) and its
// "namespace" metadata become the request_id and tenant of the call's log
// lines. A call that fails with a server fault (Internal, Unavailable,
// Unknown, DeadlineExceeded, Unimplemented, DataLoss) is logged at ERROR and
// marks the span failed; any other status (NotFound, PermissionDenied,
// InvalidArgument, ...) is a normal outcome and is logged at INFO with its
// code and message.
// Health-service calls (kubelet probes) pass through untraced and are logged
// only when they fail.
func GRPCServerInterceptor(logger *slog.Logger, tracer trace.Tracer) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if strings.HasPrefix(info.FullMethod, grpcHealthServicePrefix) {
			resp, err := handler(ctx, req)
			if err != nil {
				LoggerFromContext(ctx, logger).Warn("health probe failed",
					slog.String("method", info.FullMethod),
					slog.String("error", err.Error()),
				)
			}
			return resp, err
		}

		start := time.Now()
		md, _ := metadata.FromIncomingContext(ctx)
		ctx = otel.GetTextMapPropagator().Extract(ctx, metadataCarrier(md))

		reqID := ValidRequestID(firstFromMD(md, "x-request-id", "x-correlation-id"))
		if reqID == "" {
			reqID = uuid.NewString()
		}

		ctx = WithRequestData(ctx, reqID, logField(firstFromMD(md, "namespace")), "")
		ctx = WithOutgoingMetadata(ctx)

		ctx, span := tracer.Start(ctx, info.FullMethod,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String(SpanAttrRequestID, reqID)),
		)
		defer span.End()

		resp, err := handler(ctx, req)

		log := LoggerFromContext(ctx, logger)
		grpcCode := status.Code(err)
		span.SetAttributes(attribute.String("rpc.grpc.status_code", grpcCode.String()))
		fields := []any{
			slog.String("method", info.FullMethod),
			slog.String("grpc_code", grpcCode.String()),
			slog.Float64("latency_ms", durationMS(time.Since(start))),
		}

		switch {
		case err == nil:
			log.Info("grpc request completed", fields...)
		case grpcServerFault(grpcCode):
			recordError(span, err)
			log.Error("grpc request failed", append(fields, slog.String("error", err.Error()))...)
		default:
			log.Info("grpc request completed", append(fields, slog.String("error", err.Error()))...)
		}
		return resp, err
	}
}

// GRPCClientInterceptor propagates request_id and OTel trace context on every outgoing
// gRPC call and records client spans. Use as grpc.WithUnaryInterceptor on the client.
// A server fault (see GRPCServerInterceptor) is logged at ERROR, another
// failure at WARN; a successful call only at DEBUG, since the called service
// logs it with the same request_id and trace_id.
func GRPCClientInterceptor(logger *slog.Logger, tracer trace.Tracer) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		start := time.Now()
		ctx = WithOutgoingMetadata(ctx)
		ctx, span := tracer.Start(ctx, method, trace.WithSpanKind(trace.SpanKindClient))
		defer span.End()

		err := invoker(ctx, method, req, reply, cc, opts...)
		log := LoggerFromContext(ctx, logger)
		grpcCode := status.Code(err)
		span.SetAttributes(attribute.String("rpc.grpc.status_code", grpcCode.String()))
		fields := []any{
			slog.String("method", method),
			slog.String("grpc_code", grpcCode.String()),
			slog.Float64("latency_ms", durationMS(time.Since(start))),
		}

		switch {
		case err == nil:
			log.Debug("grpc client call completed", fields...)
		case grpcServerFault(grpcCode):
			recordError(span, err)
			log.Error("grpc client call failed", append(fields, slog.String("error", err.Error()))...)
		default:
			log.Warn("grpc client call failed", append(fields, slog.String("error", err.Error()))...)
		}
		return err
	}
}

// grpcHealthServicePrefix matches the standard gRPC health service. Its
// callers are the kubelet probes, every few seconds, forever.
const grpcHealthServicePrefix = "/grpc.health.v1.Health/"

// httpHealthPaths are the routes load balancer and kubelet probes hit. "/" is
// included because it is the ALB's default health-check path.
var httpHealthPaths = map[string]bool{"/": true, "/health": true, "/health/live": true, "/health/ready": true}

// isHTTPHealthProbe reports whether the request is a liveness/readiness probe.
// Successful probes are neither logged nor traced: on a quiet gateway they
// were nearly every line of its log, burying the requests that matter.
// Failing probes are still logged (see FiberMiddleware).
func isHTTPHealthProbe(c *fiber.Ctx) bool {
	m := c.Method()
	return (m == fiber.MethodGet || m == fiber.MethodHead) && httpHealthPaths[c.Path()]
}

// mapCarrier adapts a plain string map to an OTel propagation.TextMapCarrier.
type mapCarrier map[string]string

func (c mapCarrier) Get(key string) string { return c[strings.ToLower(key)] }
func (c mapCarrier) Set(key, value string) { c[strings.ToLower(key)] = value }
func (c mapCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// metadataCarrier adapts gRPC metadata to an OTel propagation.TextMapCarrier.
type metadataCarrier metadata.MD

func (m metadataCarrier) Get(key string) string {
	if vals := metadata.MD(m).Get(key); len(vals) > 0 {
		return vals[0]
	}
	return ""
}
func (m metadataCarrier) Set(key, value string) { metadata.MD(m).Set(key, value) }
func (m metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstFromMD(md metadata.MD, keys ...string) string {
	for _, k := range keys {
		if v := md.Get(k); len(v) > 0 && v[0] != "" {
			return v[0]
		}
	}
	return ""
}

// otlpTracesPath is the OTLP/HTTP path for spans, added to a base URL as
// OTEL_EXPORTER_OTLP_ENDPOINT does.
const otlpTracesPath = "/v1/traces"

// otlpOptions turns Config.OtlpEndpoint into exporter options, or nil when
// there is nothing to export to:
//   - "host:port": plain HTTP to host:port/v1/traces (a collector in the
//     cluster);
//   - "http://host:port[/base]" or "https://host[:port][/base]": the scheme
//     decides plain HTTP or TLS, the base path is kept and /v1/traces is
//     added unless the URL already ends with it (a hosted backend such as
//     https://otlp-gateway-....grafana.net/otlp).
//
// Headers (the backend's API key) come from OTEL_EXPORTER_OTLP_HEADERS,
// which the exporter reads itself.
func otlpOptions(endpoint string) []otlptracehttp.Option {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil
	}
	if !strings.Contains(endpoint, "://") {
		host := strings.TrimSuffix(endpoint, "/")
		if host == "" || strings.Contains(host, "/") {
			return nil
		}
		return []otlptracehttp.Option{otlptracehttp.WithEndpoint(host), otlptracehttp.WithInsecure()}
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	path := strings.TrimSuffix(u.Path, "/")
	if !strings.HasSuffix(path, otlpTracesPath) {
		path += otlpTracesPath
	}
	u.Path = path
	u.RawPath = ""
	return []otlptracehttp.Option{otlptracehttp.WithEndpointURL(u.String())}
}

// ParseLevel maps a LOG_LEVEL string ("debug", "warn"/"warning", "error";
// anything else is info) to a slog level.
func ParseLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
