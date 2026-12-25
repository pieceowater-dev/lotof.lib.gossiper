package observability

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

// Keys of the correlation fields in a log line.
const (
	LogKeyRequestID = "request_id"
	LogKeyTraceID   = "trace_id"
	LogKeySpanID    = "span_id"
	LogKeyTenant    = "tenant"
	LogKeyUser      = "user"
)

// NewContextHandler wraps next so that a record logged with a context
// (slog.InfoContext, Logger.ErrorContext, Logger.LogAttrs, ...) carries the
// correlation fields of that context: request_id, trace_id, span_id, tenant
// and user (see WithRequestData and the middleware). A field the record or
// the logger already has (Logger.With, LoggerFromContext) is not added again.
// A record logged without a context (slog.Info) passes unchanged: there is
// nothing to take the fields from. NewLogHandler includes this handler, so
// every platform logger has it. Wrapping a handler made by NewContextHandler
// returns it unchanged.
func NewContextHandler(next slog.Handler) slog.Handler {
	if _, ok := next.(*contextHandler); ok {
		return next
	}
	return &contextHandler{next: next}
}

type contextHandler struct {
	next slog.Handler
	// has marks the correlation fields added with WithAttrs: a record does
	// not show them, and they must not be added twice.
	has correlationFields
}

type correlationFields uint8

const (
	fieldRequestID correlationFields = 1 << iota
	fieldTraceID
	fieldSpanID
	fieldTenant
	fieldUser
)

func correlationField(key string) correlationFields {
	switch key {
	case LogKeyRequestID:
		return fieldRequestID
	case LogKeyTraceID:
		return fieldTraceID
	case LogKeySpanID:
		return fieldSpanID
	case LogKeyTenant:
		return fieldTenant
	case LogKeyUser:
		return fieldUser
	}
	return 0
}

func (h *contextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx == nil {
		return h.next.Handle(ctx, r)
	}
	fields := correlationAttrs(ctx)
	if len(fields) == 0 {
		return h.next.Handle(ctx, r)
	}
	have := h.has
	r.Attrs(func(a slog.Attr) bool {
		have |= correlationField(a.Key)
		return true
	})
	missing := make([]slog.Attr, 0, len(fields))
	for _, a := range fields {
		if have&correlationField(a.Key) == 0 {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		return h.next.Handle(ctx, r)
	}
	out := r.Clone()
	out.AddAttrs(missing...)
	return h.next.Handle(ctx, out)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	has := h.has
	for _, a := range attrs {
		has |= correlationField(a.Key)
	}
	return &contextHandler{next: h.next.WithAttrs(attrs), has: has}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{next: h.next.WithGroup(name), has: h.has}
}

// correlationAttrs returns the correlation fields ctx carries, in the order
// request_id, trace_id, span_id, tenant, user. Trace and span IDs are there
// whenever a span is, sampled or not.
func correlationAttrs(ctx context.Context) []slog.Attr {
	var attrs []slog.Attr
	if id := RequestID(ctx); id != "" {
		attrs = append(attrs, slog.String(LogKeyRequestID, id))
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		attrs = append(attrs,
			slog.String(LogKeyTraceID, sc.TraceID().String()),
			slog.String(LogKeySpanID, sc.SpanID().String()),
		)
	}
	if tenant, _ := ctx.Value(ctxKeyTenant).(string); tenant != "" {
		attrs = append(attrs, slog.String(LogKeyTenant, tenant))
	}
	if user, _ := ctx.Value(ctxKeyUser).(string); user != "" {
		attrs = append(attrs, slog.String(LogKeyUser, user))
	}
	return attrs
}
