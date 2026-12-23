package httpx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

const (
	// ReadinessCheckTimeout bounds one readiness check.
	ReadinessCheckTimeout = 2 * time.Second
	// readinessCacheFor is how long a result is reused, so a burst of probes
	// (several kubelets, the load balancer, an uptime check) runs the
	// checks once.
	readinessCacheFor = time.Second
)

// Readiness is the set of checks behind /health/ready (MountHealthReady,
// RegisterHealthRoutesReady) and, through Check, behind the gRPC readiness
// service (gossiper.WatchReadiness).
//
// Only local dependencies belong here: the service's own database, its own
// cache. Never another service (hub, a gateway, a msvc): when that one has
// trouble every pod of this service would drop out of rotation at once and
// turn a partial outage into a full one. A service without local
// dependencies registers nothing, and /health/ready answers 200 as before.
type Readiness struct {
	mu     sync.Mutex
	checks []readinessCheck

	cached   readinessReport
	cachedAt time.Time
	running  chan struct{} // closed when the run in flight finishes
	wasReady *bool         // last logged state, for transition logs

	now func() time.Time // tests
}

type readinessCheck struct {
	name  string
	check func(context.Context) error
}

type readinessReport struct {
	ready    bool
	statuses map[string]string // name -> "ok" | "failed"
	failed   []string
	errs     []error
}

// NewReadiness returns an empty set of readiness checks.
func NewReadiness() *Readiness {
	return &Readiness{now: time.Now}
}

// Add registers a named check, e.g. ready.Add("database", gossiper.PingDatabase(db)).
// Each run gets ReadinessCheckTimeout. Add returns r for chaining; a nil
// check is ignored.
func (r *Readiness) Add(name string, check func(context.Context) error) *Readiness {
	if r == nil || check == nil {
		return r
	}
	r.mu.Lock()
	r.checks = append(r.checks, readinessCheck{name: name, check: check})
	r.cachedAt = time.Time{}
	r.mu.Unlock()
	return r
}

// Check runs the checks and returns nil when all pass, otherwise an error
// naming the failed ones. A nil or empty Readiness is always ready. Results
// are reused for a second, and concurrent callers share one run.
func (r *Readiness) Check(ctx context.Context) error {
	rep := r.report(ctx)
	if rep.ready {
		return nil
	}
	return fmt.Errorf("not ready: %v: %w", rep.failed, errors.Join(rep.errs...))
}

func (r *Readiness) report(ctx context.Context) readinessReport {
	if r == nil {
		return readinessReport{ready: true}
	}
	for {
		r.mu.Lock()
		if len(r.checks) == 0 {
			r.mu.Unlock()
			return readinessReport{ready: true}
		}
		if !r.cachedAt.IsZero() && r.now().Sub(r.cachedAt) < readinessCacheFor {
			rep := r.cached
			r.mu.Unlock()
			return rep
		}
		if r.running != nil {
			wait := r.running
			r.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return readinessReport{ready: false, statuses: map[string]string{}, errs: []error{ctx.Err()}}
			}
		}
		done := make(chan struct{})
		r.running = done
		checks := append([]readinessCheck(nil), r.checks...)
		r.mu.Unlock()

		rep := runChecks(ctx, checks)

		r.mu.Lock()
		r.cached, r.cachedAt, r.running = rep, r.now(), nil
		r.logTransitionLocked(rep)
		r.mu.Unlock()
		close(done)
		return rep
	}
}

func runChecks(ctx context.Context, checks []readinessCheck) readinessReport {
	rep := readinessReport{ready: true, statuses: make(map[string]string, len(checks))}
	type result struct {
		i   int
		err error
	}
	results := make(chan result, len(checks))
	for i, c := range checks {
		go func(i int, c readinessCheck) {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ReadinessCheckTimeout)
			defer cancel()
			results <- result{i: i, err: safeCheck(cctx, c.check)}
		}(i, c)
	}
	errs := make([]error, len(checks))
	for range checks {
		res := <-results
		errs[res.i] = res.err
	}
	for i, c := range checks {
		if errs[i] != nil {
			rep.ready = false
			rep.statuses[c.name] = "failed"
			rep.failed = append(rep.failed, c.name)
			rep.errs = append(rep.errs, fmt.Errorf("%s: %w", c.name, errs[i]))
			continue
		}
		rep.statuses[c.name] = "ok"
	}
	return rep
}

// safeCheck runs a check and turns a panic into a failure.
func safeCheck(ctx context.Context, check func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("check panicked: %v", p)
		}
	}()
	return check(ctx)
}

func (r *Readiness) logTransitionLocked(rep readinessReport) {
	if r.wasReady != nil && *r.wasReady == rep.ready {
		return
	}
	ready := rep.ready
	r.wasReady = &ready
	if ready {
		slog.Info("readiness: ready")
		return
	}
	slog.Warn("readiness: not ready", slog.Any("failed", rep.failed), slog.Any("error", errors.Join(rep.errs...)))
}

// readyHandler answers /health/ready from ready. The body names the checks
// with "ok" or "failed" only; the reasons go to the log, not to whoever asks.
func readyHandler(serviceName string, ready *Readiness) fiber.Handler {
	return func(c *fiber.Ctx) error {
		rep := ready.report(c.UserContext())
		body := fiber.Map{"status": "ok", "service": serviceName, "check": "readiness"}
		if len(rep.statuses) > 0 {
			body["checks"] = rep.statuses
		}
		if !rep.ready {
			body["status"] = "unavailable"
			return c.Status(fiber.StatusServiceUnavailable).JSON(body)
		}
		return c.Status(fiber.StatusOK).JSON(body)
	}
}
