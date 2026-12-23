package observability

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestMaskPII_Masks(t *testing.T) {
	cases := map[string]string{
		"write to john.doe@example.com now":   "write to j***@example.com now",
		"<a@b.co>":                            "<a***@b.co>",
		"mailto:Info.Team+kz@mail.example.kz": "mailto:I***@mail.example.kz",
		"+7 701 123 45 67":                    "+*********67",
		"+77011234567":                        "+*********67",
		"8 (701) 123-45-67":                   "*********67",
		"(701) 123-45-67":                     "********67",
		"87011234567":                         "*********67",
		"phone=87011234567&x=1":               "phone=*********67&x=1",
		"7011234567":                          "********67",
		"9161234567":                          "********67",
		"+1 (555) 123-4567":                   "+*********67",
		"+44 20 7946 0958":                    "+**********58",
		"звоните 87011234567.":                "звоните *********67.",
		"тел:+7-701-123-45-67, спасибо":       "тел:+*********67, спасибо",
		"87011234567@mail.ru":                 "8***@mail.ru",
		`{"phone":"+77011234567","email":"x@y.kz"}`: `{"phone":"+*********67","email":"x***@y.kz"}`,
		"a 87011234567 and b +77071234567":          "a *********67 and b +*********67",
	}
	for in, want := range cases {
		if got := MaskPII(in); got != want {
			t.Errorf("MaskPII(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskPII_LeavesOtherDataAlone(t *testing.T) {
	for _, in := range []string{
		"",
		"plain text without anything",
		"2026-12-23T10:00:00Z",
		"2026-12-23 10:00:00",
		"550e8400-e29b-41d4-a716-446655440000",
		"12345678-1234-1234-1234-123456789012",
		"trace_id=0af7651916cd43dd8448eb211c80319c",
		"70112345678901234567890123456789",
		"192.168.100.200",
		"unix 1766448000 and 1766448000123",
		"github.com/pieceowater-dev/lotof.lib.gossiper/v2@v2.1.0",
		"postgres@localhost",
		"admin@127.0.0.1",
		"order-87011234567",
		"87011234567abc",
		"id_87011234567",
		"12.87011234567",
		"87011234567.5",
		"1 234 567 890",
		"8-7-0-1-1-2-3-4-5-6-7",
		"took 0.123456789s",
		"amount 870112345",
		"+12345",
		"x+87011234567",
	} {
		if got := MaskPII(in); got != in {
			t.Errorf("MaskPII(%q) = %q, want it unchanged", in, got)
		}
	}
}

func TestMaskingHandler_MasksMessageAttributesGroupsAndErrors(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewLogHandler(&buf, LogOptions{Format: LogFormatJSON}))
	logger.With("contact", "john@example.com").Info("call +77011234567",
		"email", "a.b@example.com",
		"count", 5,
		slog.Group("user", "phone", "87011234567", "name", "Ann"),
		"err", errors.New("x@y.com failed"),
	)
	out := buf.String()
	for _, raw := range []string{"john@example.com", "+77011234567", "a.b@example.com", "87011234567", "x@y.com"} {
		if strings.Contains(out, raw) {
			t.Errorf("raw %q leaked into %s", raw, out)
		}
	}
	for _, masked := range []string{`"contact":"j***@example.com"`, `"msg":"call +*********67"`, `"email":"a***@example.com"`, `"count":5`, `"user":{"phone":"*********67","name":"Ann"}`, `"err":"x***@y.com failed"`} {
		if !strings.Contains(out, masked) {
			t.Errorf("expected %s in %s", masked, out)
		}
	}
}

func TestMaskingHandler_WithGroupAndLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewLogHandler(&buf, LogOptions{Format: LogFormatText, Level: slog.LevelWarn}))
	logger.Info("dropped 87011234567")
	if buf.Len() != 0 {
		t.Fatalf("below the level nothing is written, got %q", buf.String())
	}
	logger.WithGroup("req").Warn("kept", "phone", "+77011234567")
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "req.phone=+*********67") {
		t.Fatalf("text output with masked grouped attribute expected, got %q", out)
	}
}

func TestNewLogHandler_KeepPII(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewLogHandler(&buf, LogOptions{KeepPII: true})).Info("x", "email", "john@example.com")
	if !strings.Contains(buf.String(), "john@example.com") {
		t.Fatalf("KeepPII must keep the value, got %q", buf.String())
	}
}

func TestNewMaskingHandler_DoesNotWrapTwice(t *testing.T) {
	h := NewMaskingHandler(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	if NewMaskingHandler(h) != h {
		t.Fatal("wrapping a masking handler again must return it unchanged")
	}
	if !IsMaskingHandler(h) || IsMaskingHandler(slog.NewJSONHandler(&bytes.Buffer{}, nil)) {
		t.Fatal("IsMaskingHandler must tell the two apart")
	}
}

func TestLogFormatFor(t *testing.T) {
	t.Setenv(LogFormatEnv, "")
	for env, want := range map[string]string{
		"development": LogFormatText,
		"local":       LogFormatText,
		"test":        LogFormatText,
		"production":  LogFormatJSON,
		"staging":     LogFormatJSON,
		"":            LogFormatJSON,
	} {
		if got := LogFormatFor(env); got != want {
			t.Errorf("LogFormatFor(%q) = %q, want %q", env, got, want)
		}
	}
	t.Setenv(LogFormatEnv, "json")
	if LogFormatFor("development") != LogFormatJSON {
		t.Error("LOG_FORMAT=json must win in development")
	}
	t.Setenv(LogFormatEnv, "TEXT")
	if LogFormatFor("production") != LogFormatText {
		t.Error("LOG_FORMAT=text must win in production")
	}
}

func TestInit_MasksOutsideDevelopmentEvenWithKeepPII(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, c := range []struct {
		env    string
		keep   bool
		masked bool
	}{
		{"production", false, true},
		{"production", true, true},
		{"", true, true},
		{"development", false, true},
		{"development", true, false},
	} {
		_, _, shutdown, err := Init(context.Background(), Config{ServiceName: "t", Environment: c.env, SampleRatio: 1, KeepPII: c.keep})
		if err != nil {
			t.Fatal(err)
		}
		_ = shutdown(context.Background())
		if got := IsMaskingHandler(slog.Default().Handler()); got != c.masked {
			t.Errorf("env=%q KeepPII=%v: masking=%v, want %v", c.env, c.keep, got, c.masked)
		}
	}
}
