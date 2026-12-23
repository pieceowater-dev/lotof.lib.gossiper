package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

func TestAddressKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.9":                   "203.0.113.9",
		"::ffff:203.0.113.9":            "203.0.113.9",
		"2001:db8:1:2:aaaa:bbbb:cccc:1": "2001:db8:1:2::/64",
		"2001:db8:1:2::ffff":            "2001:db8:1:2::/64",
		"2001:db8:1:3::1":               "2001:db8:1:3::/64",
		" 2001:db8::1 ":                 "2001:db8::/64",
		"not-an-ip":                     "not-an-ip",
		"":                              "",
	}
	for in, want := range cases {
		if got := AddressKey(in); got != want {
			t.Errorf("AddressKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClientKey(t *testing.T) {
	c, release := fiberCtx(t, "10.0.5.7", "2001:db8:1:2::77")
	defer release()
	if got := ClientKey(c); got != "2001:db8:1:2::/64" {
		t.Fatalf("ClientKey = %q", got)
	}
}

// rlDoFrom runs one request through app as if it came through a proxy at
// 10.0.0.1 for the client address xff.
func rlDoFrom(app *fiber.App, xff string) int {
	req := &fasthttp.Request{}
	req.Header.SetMethod("GET")
	req.SetRequestURI("/something")
	req.Header.Set("X-Forwarded-For", xff)
	fctx := &fasthttp.RequestCtx{}
	fctx.Init(req, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 4000}, nil)
	app.Handler()(fctx)
	return fctx.Response.StatusCode()
}

func TestRateLimit_IPv6CountsBySlash64(t *testing.T) {
	app := rlApp(RateLimitConfig{AnonymousPerMinute: 40})
	// capacity max(10, 40/4) = 10: ten requests from ten addresses of one /64
	// use up the bucket, the eleventh is refused.
	for i := 0; i < 10; i++ {
		if code := rlDoFrom(app, fmt.Sprintf("2001:db8:1:2::%x", i+1)); code != 200 {
			t.Fatalf("request %d refused early: %d", i, code)
		}
	}
	if code := rlDoFrom(app, "2001:db8:1:2::ffff"); code != 429 {
		t.Fatalf("a new address from the same /64 must share the bucket, got %d", code)
	}
	if code := rlDoFrom(app, "2001:db8:1:3::1"); code != 200 {
		t.Fatalf("another /64 has its own bucket, got %d", code)
	}
	if code := rlDoFrom(app, "203.0.113.9"); code != 200 {
		t.Fatalf("IPv4 is unaffected, got %d", code)
	}
}

func readyBody(t *testing.T, app *fiber.App) (int, map[string]any) {
	t.Helper()
	code, _, body := do(t, app, "GET", "/health/ready", nil)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return code, m
}

func TestReadiness_NoChecksStays200(t *testing.T) {
	for _, ready := range []*Readiness{nil, NewReadiness()} {
		app := fiber.New()
		MountHealthReady(app, "svc", true, ready)
		code, body := readyBody(t, app)
		if code != 200 || body["status"] != "ok" || body["check"] != "readiness" || body["checks"] != nil {
			t.Fatalf("no checks must answer the plain 200, got %d %v", code, body)
		}
		if err := ready.Check(context.Background()); err != nil {
			t.Fatalf("no checks means ready, got %v", err)
		}
	}
}

func TestReadiness_FailingCheckGives503WithoutTheReason(t *testing.T) {
	var dbDown atomic.Bool
	dbDown.Store(true)
	ready := NewReadiness().
		Add("database", func(context.Context) error {
			if dbDown.Load() {
				return errors.New("dial tcp 10.0.0.5:5432: connection refused")
			}
			return nil
		}).
		Add("cache", func(context.Context) error { return nil }).
		Add("ignored", nil)
	now := time.Unix(1_000_000, 0)
	ready.now = func() time.Time { return now }

	app := fiber.New()
	RegisterHealthRoutesReady(app, "svc", ready)
	code, body := readyBody(t, app)
	checks, _ := body["checks"].(map[string]any)
	if code != 503 || body["status"] != "unavailable" || checks["database"] != "failed" || checks["cache"] != "ok" || len(checks) != 2 {
		t.Fatalf("a failing check must give 503 naming it, got %d %v", code, body)
	}
	if _, _, raw := do(t, app, "GET", "/health/ready", nil); strings.Contains(raw, "10.0.0.5") {
		t.Fatalf("the reason must not reach the caller: %s", raw)
	}
	err := ready.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database") || strings.Contains(err.Error(), "cache:") {
		t.Fatalf("Check must name the failed check, got %v", err)
	}
	for _, p := range []string{"/health", "/health/live"} {
		if c, _, _ := do(t, app, "GET", p, nil); c != 200 {
			t.Fatalf("%s must not run checks, got %d", p, c)
		}
	}

	dbDown.Store(false)
	if code, _ := readyBody(t, app); code != 503 {
		t.Fatalf("within a second the cached result is reused, got %d", code)
	}
	now = now.Add(2 * time.Second)
	if code, body := readyBody(t, app); code != 200 || body["status"] != "ok" {
		t.Fatalf("after the cache the fresh result counts, got %d %v", code, body)
	}
}

func TestReadiness_SharesOneRunAndSurvivesPanicsAndTimeouts(t *testing.T) {
	var runs atomic.Int32
	release := make(chan struct{})
	ready := NewReadiness().Add("slow", func(ctx context.Context) error {
		runs.Add(1)
		<-release
		return nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ready.Check(context.Background())
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("concurrent probes must share one run, got %d", runs.Load())
	}

	panicky := NewReadiness().Add("boom", func(context.Context) error { panic("x") })
	if err := panicky.Check(context.Background()); err == nil {
		t.Fatal("a panicking check is a failure")
	}

	if testing.Short() {
		return
	}
	stuck := NewReadiness().Add("stuck", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	start := time.Now()
	if err := stuck.Check(context.Background()); err == nil || time.Since(start) > ReadinessCheckTimeout+time.Second {
		t.Fatalf("a hanging check must fail after ReadinessCheckTimeout, got %v after %v", err, time.Since(start))
	}
}
