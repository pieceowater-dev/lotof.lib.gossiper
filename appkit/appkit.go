// Package appkit holds the scaffolding every service's cmd/server/main.go and
// cfg package used to copy: the start/stop-on-signal main loop and the
// environment helpers.
package appkit

import (
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
)

// Application is what a service's internal.NewApp() returns.
type Application interface {
	// Start blocks while the service runs.
	Start()
	// Stop shuts the service down.
	Stop()
}

// Run starts app, waits for SIGINT/SIGTERM and stops it gracefully. It is the
// whole body of a service's main(). Before starting it makes sure slog's
// default logger masks e-mail addresses and phone numbers (see RunWith).
func Run(app Application) {
	RunWith(app)
}

// Option changes what RunWith and RunE do.
type Option func(*options)

type options struct {
	keepLogger bool
}

func buildOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// WithoutLogger leaves slog's default logger exactly as the service set it:
// no platform handler and no masking added.
func WithoutLogger() Option {
	return func(o *options) { o.keepLogger = true }
}

// RunWith is Run with options. Unless WithoutLogger is given it first
// settles the default logger: one that already masks (observability.Init,
// SetupLogger) stays as it is; slog's built-in one is replaced by
// SetupLogger; any other handler the service installed keeps its format and
// gets the masking wrapped around it.
func RunWith(app Application, opts ...Option) {
	o := buildOptions(opts)
	if !o.keepLogger {
		ensureLogger()
	}
	run(app)
}

// RunE is Run for a constructor that can fail:
//
//	func main() { appkit.RunE(internal.NewApp()) }
//
// with NewApp returning (*App, error). A non-nil err is logged and the
// process exits with status 1 before anything starts, so a service whose
// database is unreachable stops at once with a clear line instead of running
// on with a nil handle.
func RunE(app Application, err error, opts ...Option) {
	o := buildOptions(opts)
	if !o.keepLogger {
		ensureLogger()
	}
	if err != nil {
		slog.Error("application failed to start", slog.Any("error", err))
		exit(1)
		return
	}
	if app == nil {
		slog.Error("application failed to start: the constructor returned no application")
		exit(1)
		return
	}
	run(app)
}

// exit is os.Exit, replaceable in tests.
var (
	osExit = os.Exit
	exit   = osExit
)

func run(app Application) {
	go app.Start()
	slog.Info("Application started successfully")

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt, syscall.SIGTERM)

	<-signalChan
	slog.Info("Received shutdown signal")

	app.Stop()
	slog.Info("Application stopped successfully")
}

// Env is the environment variable's value, or def when it is not set.
func Env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// EnvFloat is Env parsed as a float; def when unset or unparsable.
func EnvFloat(key string, def float64) float64 {
	if v, ok := os.LookupEnv(key); ok {
		if parsed, err := strconv.ParseFloat(v, 64); err == nil {
			return parsed
		}
	}
	return def
}

// EnvInt is Env parsed as an int; def when unset or unparsable.
func EnvInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok {
		if parsed, err := strconv.Atoi(v); err == nil {
			return parsed
		}
	}
	return def
}

// EnvBool is true only for the value "true"; def when unset.
func EnvBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok {
		return v == "true"
	}
	return def
}

// NormalizePostgresDSN adds the query parameters the shared tenant pool needs
// (no prepared-statement cache, simple protocol) unless the DSN sets them.
func NormalizePostgresDSN(raw string) string {
	if raw == "" {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	query := parsed.Query()
	if query.Get("statement_cache_capacity") == "" {
		query.Set("statement_cache_capacity", "0")
	}
	if query.Get("default_query_exec_mode") == "" {
		query.Set("default_query_exec_mode", "simple_protocol")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
