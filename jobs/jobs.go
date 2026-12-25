// Package jobs runs a service's periodic background work so that it runs at
// most once per interval across all replicas, never twice at the same time,
// and keeps its schedule across restarts.
//
// The schedule lives in Postgres, in public.gossiper_job_schedule (one row per
// job name, created on first use). A run goes like this:
//
//  1. the row says when the job is due next (next_run_at, on the database
//     clock, so the pods' clocks do not matter); a replica sleeps until then;
//  2. the replica takes a session advisory lock for the job on a connection of
//     its own; a replica that cannot get it leaves the run to the one that did;
//  3. with the lock held it checks the row again and moves next_run_at one
//     interval ahead before it starts, so a crash during the run does not
//     repeat the run before the next interval;
//  4. it runs the function, writes the result (last_error, last_finished_at)
//     and releases the lock.
//
// The lock stays held while the function runs. Should its connection break
// (a database restart), the run's context is cancelled with ErrLockLost, so
// the function does not go on unguarded.
//
// A new job runs at once; after that a restart does not bring a run forward.
// If a deploy shortens the interval, the next run moves forward to at most
// one new interval from now.
//
// Names are unique per database: prefix them with the service when several
// services share one. Jobs belong in the services that own the data, not in
// gateways. The function should be safe to run again: a run cut short by a
// shutdown, a timeout or a lost lock is not resumed.
package jobs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gorm"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"
)

// MinInterval is the shortest interval Every accepts.
const MinInterval = time.Second

const (
	lockSpace        = "gossiper.jobs"
	maxNameLen       = 200
	maxErrorLen      = 1000
	defaultPoll      = time.Minute
	defaultKeepEvery = 30 * time.Second
	opTimeout        = 10 * time.Second
	maxJitter        = 250 * time.Millisecond
)

// ErrLockLost is the cause of a run's cancellation when the connection that
// holds the job's lock breaks.
var ErrLockLost = errors.New("jobs: the lock connection broke")

// DB is the slice of gossiper.Database this package needs.
type DB interface {
	GetDB() *gorm.DB
}

// Func is the work of one run.
type Func func(ctx context.Context) error

// Option configures a job.
type Option func(*config)

type config struct {
	timeout   time.Duration
	retry     time.Duration
	poll      time.Duration
	keepEvery time.Duration
	logger    *slog.Logger
}

// WithTimeout bounds one run; by default a run may take one interval.
func WithTimeout(d time.Duration) Option {
	return func(c *config) { c.timeout = d }
}

// WithRetry brings the next run forward to d after a failed run (an error, a
// panic, a timeout), when d is shorter than the interval. Without it a failed
// run waits for the next interval like a good one.
func WithRetry(d time.Duration) Option {
	return func(c *config) { c.retry = d }
}

// WithPoll sets the longest sleep between two looks at the schedule (one
// minute by default), so a run moved forward by hand in the table is picked
// up within that time.
func WithPoll(d time.Duration) Option {
	return func(c *config) { c.poll = d }
}

// WithLogger sets the logger (slog.Default otherwise).
func WithLogger(l *slog.Logger) Option {
	return func(c *config) { c.logger = l }
}

type job struct {
	db       DB
	name     string
	interval time.Duration
	fn       Func
	cfg      config
	runner   string
}

func newJob(db DB, name string, interval time.Duration, fn Func, opts []Option) (*job, error) {
	name = strings.TrimSpace(name)
	switch {
	case db == nil:
		return nil, errors.New("jobs: no database")
	case name == "":
		return nil, errors.New("jobs: the job needs a name")
	case len(name) > maxNameLen:
		return nil, fmt.Errorf("jobs: the name is longer than %d bytes", maxNameLen)
	case interval < MinInterval:
		return nil, fmt.Errorf("jobs: %s: interval %s is shorter than %s", name, interval, MinInterval)
	case fn == nil:
		return nil, fmt.Errorf("jobs: %s: no function", name)
	}
	cfg := config{poll: defaultPoll, keepEvery: defaultKeepEvery}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.timeout <= 0 {
		cfg.timeout = interval
	}
	if cfg.poll <= 0 {
		cfg.poll = defaultPoll
	}
	if cfg.keepEvery <= 0 {
		cfg.keepEvery = defaultKeepEvery
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	runner, _ := os.Hostname()
	return &job{db: db, name: name, interval: interval, fn: fn, cfg: cfg, runner: runner}, nil
}

// Every runs fn every interval until ctx ends (see the package doc) and then
// returns nil. It returns an error at once only for invalid arguments; a
// failing run or an unreachable database is logged and tried again.
func Every(ctx context.Context, db DB, name string, interval time.Duration, fn Func, opts ...Option) error {
	j, err := newJob(db, name, interval, fn, opts)
	if err != nil {
		return err
	}
	j.loop(ctx)
	return nil
}

// Start checks the arguments like Every and then runs Every in a goroutine of
// its own, so a service can start its jobs in one line each and still fail
// fast on a typo.
func Start(ctx context.Context, db DB, name string, interval time.Duration, fn Func, opts ...Option) error {
	j, err := newJob(db, name, interval, fn, opts)
	if err != nil {
		return err
	}
	go j.loop(ctx)
	return nil
}

// RunOnce makes one attempt: it runs fn when the job is due and no other
// replica holds it. err is the run's error when ran is true, and a database
// error otherwise. It suits a service that keeps its own loop for now.
func RunOnce(ctx context.Context, db DB, name string, interval time.Duration, fn Func, opts ...Option) (ran bool, err error) {
	j, err := newJob(db, name, interval, fn, opts)
	if err != nil {
		return false, err
	}
	ran, _, err = j.attempt(ctx)
	return ran, err
}

func (j *job) loop(ctx context.Context) {
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		ran, wait, err := j.attempt(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil && !ran:
			j.cfg.logger.Warn("job: schedule unavailable, trying again", slog.String("job", j.name),
				slog.Duration("retry_in", backoff), slog.Any("error", err))
			wait = backoff
			backoff = min(backoff*2, j.cfg.poll)
		default:
			backoff = 5 * time.Second
		}
		wait = min(wait, j.cfg.poll)
		// A little jitter keeps the replicas from asking at the same instant.
		wait += time.Duration(time.Now().UnixNano() % int64(maxJitter))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// attempt is one look at the schedule and, when the job is due and free, one
// run. wait is how long to sleep before the next look.
func (j *job) attempt(ctx context.Context) (ran bool, wait time.Duration, err error) {
	gdb := j.db.GetDB()
	if gdb == nil {
		return false, 0, errors.New("jobs: the database is not open")
	}
	pool, err := gdb.DB()
	if err != nil {
		return false, 0, err
	}
	if err := ensureTable(ctx, pool); err != nil {
		return false, 0, fmt.Errorf("jobs: schedule table: %w", err)
	}

	wait, err = j.untilDue(ctx, pool)
	if err != nil || wait > 0 {
		return false, wait, err
	}

	conn, err := j.lock(ctx, pool)
	if err != nil {
		return false, 0, err
	}
	if conn == nil {
		// Another replica runs it right now.
		return false, min(j.cfg.poll, j.interval), nil
	}
	defer j.unlock(ctx, conn)

	claimed, err := j.claim(ctx, conn)
	if err != nil {
		return false, 0, err
	}
	if !claimed {
		// Another replica ran it between the look and the lock.
		return false, time.Second, nil
	}

	// Every run is its own trace with its own request ID: the lines the job
	// logs with its context and the gRPC calls it makes can be found together.
	runCtx, end := observability.StartBackground(ctx, "job "+j.name, attribute.String("job.name", j.name))
	log := observability.LoggerFromContext(runCtx, j.cfg.logger)
	started := time.Now()
	log.Debug("job started", slog.String("job", j.name))
	runErr := j.run(runCtx, conn)
	end(runErr)
	if runErr != nil {
		log.Warn("job failed", slog.String("job", j.name),
			slog.Duration("took", time.Since(started)), slog.Any("error", runErr))
	} else {
		log.Debug("job finished", slog.String("job", j.name), slog.Duration("took", time.Since(started)))
	}
	return true, j.finish(ctx, conn, pool, runErr), runErr
}

// untilDue reads how long until the job is due, creating its row (due now)
// on first use and pulling a run that is further away than one interval in
// to one interval from now.
func (j *job) untilDue(ctx context.Context, pool *sql.DB) (time.Duration, error) {
	octx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var secs float64
	err := pool.QueryRowContext(octx,
		`SELECT EXTRACT(EPOCH FROM (next_run_at - now()))::float8 FROM public.gossiper_job_schedule WHERE name = $1`,
		j.name).Scan(&secs)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = pool.ExecContext(octx,
			`INSERT INTO public.gossiper_job_schedule (name, next_run_at) VALUES ($1, now()) ON CONFLICT (name) DO NOTHING`,
			j.name)
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	wait := time.Duration(secs * float64(time.Second))
	if wait > j.interval {
		_, err = pool.ExecContext(octx,
			`UPDATE public.gossiper_job_schedule SET next_run_at = now() + $2::bigint * interval '1 millisecond', updated_at = now()
			 WHERE name = $1 AND next_run_at > now() + $2::bigint * interval '1 millisecond'`,
			j.name, j.interval.Milliseconds())
		return j.interval, err
	}
	return max(wait, 0), nil
}

// lock takes the job's advisory lock on a connection of its own: the lock
// belongs to the Postgres session, and the pool could hand the unlock to a
// different session. nil, nil means another session holds it.
func (j *job) lock(ctx context.Context, pool *sql.DB) (*sql.Conn, error) {
	octx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	conn, err := pool.Conn(octx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(octx, `SELECT pg_try_advisory_lock(hashtext($1), hashtext($2))`, lockSpace, j.name).Scan(&locked); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !locked {
		_ = conn.Close()
		return nil, nil
	}
	return conn, nil
}

func (j *job) unlock(ctx context.Context, conn *sql.Conn) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
	defer cancel()
	// The session goes back to the pool afterwards, so an unlock that failed
	// must not leave the lock behind: the connection is thrown away instead.
	if _, err := conn.ExecContext(octx, `SELECT pg_advisory_unlock(hashtext($1), hashtext($2))`, lockSpace, j.name); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = conn.Close()
}

// claim moves next_run_at one interval ahead if the job is still due.
func (j *job) claim(ctx context.Context, conn *sql.Conn) (bool, error) {
	octx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	res, err := conn.ExecContext(octx,
		`UPDATE public.gossiper_job_schedule
		 SET next_run_at = now() + $2::bigint * interval '1 millisecond', last_started_at = now(),
		     last_runner = $3, run_count = run_count + 1, updated_at = now()
		 WHERE name = $1 AND next_run_at <= now()`,
		j.name, j.interval.Milliseconds(), j.runner)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// run calls fn with the run's timeout, turns a panic into an error and keeps
// an eye on the lock connection meanwhile.
func (j *job) run(ctx context.Context, conn *sql.Conn) (err error) {
	runCtx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)
	runCtx, cancel := context.WithTimeout(runCtx, j.cfg.timeout)
	defer cancel()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		j.keep(runCtx, conn, cancelCause, stop)
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	defer func() {
		if r := recover(); r != nil {
			observability.LoggerFromContext(ctx, j.cfg.logger).Error("job panicked", slog.String("job", j.name),
				slog.String("panic", fmt.Sprint(r)), slog.String("stack", string(debug.Stack())))
			err = fmt.Errorf("jobs: %s panicked: %v", j.name, r)
		}
		if err != nil && errors.Is(context.Cause(runCtx), ErrLockLost) && !errors.Is(err, ErrLockLost) {
			err = fmt.Errorf("%w: %w", ErrLockLost, err)
		}
	}()
	return j.fn(runCtx)
}

// keep pings the lock connection and cancels the run when it breaks: the
// lock went with it, and another replica could start the job.
func (j *job) keep(ctx context.Context, conn *sql.Conn, cancel context.CancelCauseFunc, stop <-chan struct{}) {
	t := time.NewTicker(j.cfg.keepEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err := conn.PingContext(pctx)
			pcancel()
			if err != nil {
				observability.LoggerFromContext(ctx, j.cfg.logger).Error("job: the lock connection broke, cancelling the run",
					slog.String("job", j.name), slog.Any("error", err))
				cancel(ErrLockLost)
				return
			}
		}
	}
}

// finish writes the result of a run and returns how long until the next one.
func (j *job) finish(ctx context.Context, conn *sql.Conn, pool *sql.DB, runErr error) time.Duration {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
	defer cancel()
	var errText sql.NullString
	var retryMS int64
	if runErr != nil {
		text := observability.MaskPII(runErr.Error())
		if len(text) > maxErrorLen {
			text = text[:maxErrorLen]
		}
		errText = sql.NullString{String: text, Valid: true}
		if j.cfg.retry > 0 && j.cfg.retry < j.interval {
			retryMS = j.cfg.retry.Milliseconds()
		}
	}
	const q = `UPDATE public.gossiper_job_schedule
		SET last_finished_at = now(), last_error = $2, updated_at = now(),
		    next_run_at = CASE WHEN $3::bigint > 0
		        THEN LEAST(next_run_at, now() + $3::bigint * interval '1 millisecond') ELSE next_run_at END
		WHERE name = $1
		RETURNING GREATEST(EXTRACT(EPOCH FROM (next_run_at - now())), 0)::float8`
	var secs float64
	err := conn.QueryRowContext(octx, q, j.name, errText, retryMS).Scan(&secs)
	if err != nil {
		// The lock connection may be what broke; the pool still works.
		err = pool.QueryRowContext(octx, q, j.name, errText, retryMS).Scan(&secs)
	}
	if err != nil {
		j.cfg.logger.Warn("job: result not recorded", slog.String("job", j.name), slog.Any("error", err))
		return min(j.cfg.poll, j.interval)
	}
	return time.Duration(secs * float64(time.Second))
}

var tables sync.Map // *sql.DB -> struct{}: the schedule table is known to exist

// ensureTable creates the schedule table once per process and database. The
// creation runs under a transaction lock, so replicas starting together do
// not trip over each other's CREATE TABLE.
func ensureTable(ctx context.Context, pool *sql.DB) error {
	if _, ok := tables.Load(pool); ok {
		return nil
	}
	octx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var exists bool
	if err := pool.QueryRowContext(octx, `SELECT to_regclass('public.gossiper_job_schedule') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		tx, err := pool.BeginTx(octx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(octx, `SELECT pg_advisory_xact_lock(hashtext($1), 0)`, lockSpace); err != nil {
			return err
		}
		if _, err := tx.ExecContext(octx, `CREATE TABLE IF NOT EXISTS public.gossiper_job_schedule (
			name TEXT PRIMARY KEY,
			next_run_at TIMESTAMPTZ NOT NULL,
			last_started_at TIMESTAMPTZ,
			last_finished_at TIMESTAMPTZ,
			last_error TEXT,
			last_runner TEXT,
			run_count BIGINT NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	tables.Store(pool, struct{}{})
	return nil
}
