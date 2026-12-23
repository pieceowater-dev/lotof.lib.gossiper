package appkit

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"

	// The services' images may come without a time zone database; without
	// it time.LoadLocation("Asia/Almaty") fails. The embedded copy is used
	// only when the system has none.
	_ "time/tzdata"
)

// SetupLogger makes the platform log handler slog's default and returns its
// logger: JSON lines on stdout (text when ENVIRONMENT is a development value
// or LOG_FORMAT=text, see observability.LogFormatFor), the level from
// LOG_LEVEL (info by default), e-mail addresses and phone numbers masked.
// observability.Init installs the same handler with the service's own
// settings; this is for code that runs without it.
func SetupLogger() *slog.Logger {
	logger := slog.New(observability.NewLogHandler(os.Stdout, observability.LogOptions{
		Format:    observability.LogFormatFor(os.Getenv("ENVIRONMENT")),
		Level:     observability.ParseLevel(os.Getenv("LOG_LEVEL")),
		AddSource: true,
	}))
	slog.SetDefault(logger)
	return logger
}

// ensureLogger settles slog's default logger for Run (see RunWith).
func ensureLogger() {
	h := slog.Default().Handler()
	switch {
	case observability.IsMaskingHandler(h):
	case isBuiltinDefaultHandler(h):
		SetupLogger()
	default:
		slog.SetDefault(slog.New(observability.NewMaskingHandler(h)))
	}
}

// isBuiltinDefaultHandler reports whether h is slog's own default handler
// (unexported). It writes through the log package, which slog.SetDefault
// points back at the new default, so it must be replaced, never wrapped.
func isBuiltinDefaultHandler(h slog.Handler) bool {
	return fmt.Sprintf("%T", h) == "*slog.defaultHandler"
}
