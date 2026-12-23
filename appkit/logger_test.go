package appkit

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"
)

// keepDefaults restores slog's default logger and the log package's output
// after a test that changes them.
func keepDefaults(t *testing.T) {
	t.Helper()
	prev, w, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(w)
		log.SetFlags(flags)
	})
}

func TestEnsureLogger_ReplacesTheBuiltinDefault(t *testing.T) {
	keepDefaults(t)
	if !isBuiltinDefaultHandler(slog.Default().Handler()) {
		t.Skip("another test changed the default logger")
	}
	ensureLogger()
	if !observability.IsMaskingHandler(slog.Default().Handler()) {
		t.Fatalf("the built-in default must be replaced by the masking handler, got %T", slog.Default().Handler())
	}
}

func TestEnsureLogger_WrapsACustomHandler(t *testing.T) {
	keepDefaults(t)
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	ensureLogger()
	slog.Info("call 87011234567", "email", "john@example.com")
	out := buf.String()
	if strings.Contains(out, "87011234567") || strings.Contains(out, "john@example.com") || !strings.Contains(out, `"email":"j***@example.com"`) {
		t.Fatalf("a custom handler keeps its format and gets masking, got %q", out)
	}
}

func TestEnsureLogger_KeepsAMaskingHandler(t *testing.T) {
	keepDefaults(t)
	l := slog.New(observability.NewLogHandler(&bytes.Buffer{}, observability.LogOptions{}))
	slog.SetDefault(l)
	ensureLogger()
	if slog.Default() != l {
		t.Fatal("a default that already masks must stay as it is")
	}
}

func TestRunE_ExitsOnError(t *testing.T) {
	keepDefaults(t)
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	code := -1
	exit = func(c int) { code = c }
	t.Cleanup(func() { exit = osExit })

	started := false
	RunE(fakeApp{start: func() { started = true }}, errors.New("database: unreachable for owner@example.com"))
	if code != 1 || started {
		t.Fatalf("an error must exit 1 before starting, got code=%d started=%v", code, started)
	}
	if !strings.Contains(buf.String(), "application failed to start") || strings.Contains(buf.String(), "owner@example.com") {
		t.Fatalf("the error must be logged, masked, got %q", buf.String())
	}

	code = -1
	RunE(nil, nil, WithoutLogger())
	if code != 1 {
		t.Fatalf("no application must exit 1, got %d", code)
	}
}

func TestRunWith_WithoutLoggerLeavesTheDefault(t *testing.T) {
	keepDefaults(t)
	l := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	slog.SetDefault(l)
	o := buildOptions([]Option{WithoutLogger(), nil})
	if !o.keepLogger {
		t.Fatal("WithoutLogger must be recorded")
	}
	if slog.Default() != l {
		t.Fatal("the default must be untouched")
	}
}

func TestTimeZoneDatabaseIsAvailable(t *testing.T) {
	if _, err := time.LoadLocation("Asia/Almaty"); err != nil {
		t.Fatalf("time zones must load even without a system database: %v", err)
	}
}

type fakeApp struct{ start func() }

func (a fakeApp) Start() {
	if a.start != nil {
		a.start()
	}
}
func (fakeApp) Stop() {}
