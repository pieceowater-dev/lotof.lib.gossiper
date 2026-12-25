package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/observability"
)

type gormDB struct{ db *gorm.DB }

func (g gormDB) GetDB() *gorm.DB { return g.db }

func noop(context.Context) error { return nil }

func TestArgumentsAreCheckedBeforeAnyWork(t *testing.T) {
	db := gormDB{}
	cases := []struct {
		name     string
		db       DB
		job      string
		interval time.Duration
		fn       Func
	}{
		{"no database", nil, "x", time.Minute, noop},
		{"no name", db, "  ", time.Minute, noop},
		{"long name", db, strings.Repeat("x", maxNameLen+1), time.Minute, noop},
		{"short interval", db, "x", 500 * time.Millisecond, noop},
		{"no function", db, "x", time.Minute, nil},
	}
	for _, c := range cases {
		if err := Every(context.Background(), c.db, c.job, c.interval, c.fn); err == nil {
			t.Errorf("%s: Every accepted it", c.name)
		}
		if err := Start(context.Background(), c.db, c.job, c.interval, c.fn); err == nil {
			t.Errorf("%s: Start accepted it", c.name)
		}
		if _, err := RunOnce(context.Background(), c.db, c.job, c.interval, c.fn); err == nil {
			t.Errorf("%s: RunOnce accepted it", c.name)
		}
	}
}

func TestDefaults(t *testing.T) {
	j, err := newJob(gormDB{}, " sync ", time.Hour, noop, []Option{nil, WithRetry(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if j.name != "sync" || j.cfg.timeout != time.Hour || j.cfg.poll != defaultPoll || j.cfg.retry != time.Minute || j.cfg.logger == nil {
		t.Fatalf("defaults: %+v", j.cfg)
	}
	j, _ = newJob(gormDB{}, "sync", time.Hour, noop, []Option{WithTimeout(5 * time.Minute), WithPoll(10 * time.Second)})
	if j.cfg.timeout != 5*time.Minute || j.cfg.poll != 10*time.Second {
		t.Fatalf("options: %+v", j.cfg)
	}
}

func TestAClosedDatabaseIsAnError(t *testing.T) {
	ran, err := RunOnce(context.Background(), gormDB{}, "x", time.Minute, noop)
	if ran || err == nil {
		t.Fatalf("ran %v, err %v", ran, err)
	}
}

// The tests below need a real Postgres; they run only when
// GOSSIPER_TEST_PG_DSN points at one (a throwaway database is enough).

func openTestDB(t *testing.T) gormDB {
	t.Helper()
	dsn := os.Getenv("GOSSIPER_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GOSSIPER_TEST_PG_DSN is not set")
	}
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return gormDB{db: db}
}

func jobName(t *testing.T, db gormDB) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	name := "test." + t.Name() + "." + hex.EncodeToString(b)
	t.Cleanup(func() { db.db.Exec(`DELETE FROM public.gossiper_job_schedule WHERE name = ?`, name) })
	return name
}

type row struct {
	UntilNext float64
	LastError *string
	RunCount  int64
	Runner    *string
}

func readRow(t *testing.T, db gormDB, name string) row {
	t.Helper()
	var r row
	err := db.db.Raw(`SELECT EXTRACT(EPOCH FROM (next_run_at - now()))::float8 AS until_next, last_error, run_count, last_runner AS runner
		FROM public.gossiper_job_schedule WHERE name = ?`, name).Scan(&r).Error
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func makeDue(t *testing.T, db gormDB, name string) {
	t.Helper()
	if err := db.db.Exec(`UPDATE public.gossiper_job_schedule SET next_run_at = now() WHERE name = ?`, name).Error; err != nil {
		t.Fatal(err)
	}
}

func TestTwoReplicasRunOnceAnIntervalAndNeverTogetherPG(t *testing.T) {
	first, second := openTestDB(t), openTestDB(t)
	name := jobName(t, first)

	var (
		mu      sync.Mutex
		starts  []time.Time
		running atomic.Int32
		overlap atomic.Bool
	)
	fn := func(ctx context.Context) error {
		if running.Add(1) > 1 {
			overlap.Store(true)
		}
		defer running.Add(-1)
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3600*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for _, db := range []gormDB{first, second} {
		wg.Add(1)
		go func(db gormDB) {
			defer wg.Done()
			if err := Every(ctx, db, name, time.Second, fn, WithPoll(200*time.Millisecond)); err != nil {
				t.Errorf("Every: %v", err)
			}
		}(db)
	}
	wg.Wait()

	if overlap.Load() {
		t.Fatal("two runs overlapped")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) < 3 || len(starts) > 5 {
		t.Fatalf("%d runs in 3.6s at 1s, want 3 to 5", len(starts))
	}
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < 900*time.Millisecond {
			t.Fatalf("runs %d and %d only %s apart", i-1, i, gap)
		}
	}
	if r := readRow(t, first, name); r.RunCount != int64(len(starts)) || r.Runner == nil || *r.Runner == "" {
		t.Fatalf("row: %+v, runs %d", r, len(starts))
	}
}

func TestTheScheduleSurvivesARestartPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	calls := 0
	fn := func(context.Context) error { calls++; return nil }

	if ran, err := RunOnce(context.Background(), db, name, time.Hour, fn); !ran || err != nil {
		t.Fatalf("first run: ran %v, err %v", ran, err)
	}
	// A new process with a pool of its own.
	restarted := openTestDB(t)
	if ran, err := RunOnce(context.Background(), restarted, name, time.Hour, fn); ran || err != nil {
		t.Fatalf("after a restart: ran %v, err %v", ran, err)
	}
	if calls != 1 {
		t.Fatalf("fn ran %d times", calls)
	}
	if r := readRow(t, restarted, name); r.UntilNext < 3590 || r.UntilNext > 3610 {
		t.Fatalf("next run in %.0fs, want about an hour", r.UntilNext)
	}

	// A deploy shortens the interval: the next run moves in to one new
	// interval from now.
	if ran, err := RunOnce(context.Background(), restarted, name, time.Second, fn); ran || err != nil {
		t.Fatalf("shortened interval: ran %v, err %v", ran, err)
	}
	if r := readRow(t, restarted, name); r.UntilNext > 1.5 {
		t.Fatalf("next run in %.1fs after the interval shrank to 1s", r.UntilNext)
	}
	time.Sleep(1200 * time.Millisecond)
	if ran, err := RunOnce(context.Background(), restarted, name, time.Second, fn); !ran || err != nil {
		t.Fatalf("after the new interval: ran %v, err %v", ran, err)
	}
}

func TestALockHeldElsewhereSkipsTheRunPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	sqlDB, _ := db.db.DB()
	holder, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(context.Background(), `SELECT pg_advisory_lock(hashtext($1), hashtext($2))`, lockSpace, name); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fn := func(context.Context) error { calls++; return nil }
	if ran, err := RunOnce(context.Background(), db, name, time.Hour, fn); ran || err != nil || calls != 0 {
		t.Fatalf("with the lock held elsewhere: ran %v, err %v, calls %d", ran, err, calls)
	}
	if _, err := holder.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext($1), hashtext($2))`, lockSpace, name); err != nil {
		t.Fatal(err)
	}
	if ran, err := RunOnce(context.Background(), db, name, time.Hour, fn); !ran || err != nil || calls != 1 {
		t.Fatalf("after the release: ran %v, err %v, calls %d", ran, err, calls)
	}
}

func TestAFailedRunIsRecordedAndRetriedPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	boom := errors.New("sync failed for owner@example.com")
	ran, err := RunOnce(context.Background(), db, name, time.Hour, func(context.Context) error { return boom }, WithRetry(time.Second))
	if !ran || !errors.Is(err, boom) {
		t.Fatalf("ran %v, err %v", ran, err)
	}
	r := readRow(t, db, name)
	if r.LastError == nil || *r.LastError != "sync failed for o***@example.com" {
		t.Fatalf("last_error = %v (the e-mail must be masked)", r.LastError)
	}
	if r.UntilNext > 1.5 {
		t.Fatalf("retry in %.1fs, want about 1s", r.UntilNext)
	}
	time.Sleep(1200 * time.Millisecond)
	if ran, err := RunOnce(context.Background(), db, name, time.Hour, noop, WithRetry(time.Second)); !ran || err != nil {
		t.Fatalf("retry: ran %v, err %v", ran, err)
	}
	if r := readRow(t, db, name); r.LastError != nil || r.UntilNext < 3590 {
		t.Fatalf("after a good run: %+v", r)
	}

	// Without WithRetry a failed run waits a whole interval.
	makeDue(t, db, name)
	if ran, _ := RunOnce(context.Background(), db, name, time.Hour, func(context.Context) error { return boom }); !ran {
		t.Fatal("did not run")
	}
	if r := readRow(t, db, name); r.UntilNext < 3590 {
		t.Fatalf("failed run without retry: next in %.0fs", r.UntilNext)
	}
}

func TestAPanicIsAFailedRunAndFreesTheLockPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	ran, err := RunOnce(context.Background(), db, name, time.Hour, func(context.Context) error { panic("nil map") })
	if !ran || err == nil || !strings.Contains(err.Error(), "panicked: nil map") {
		t.Fatalf("ran %v, err %v", ran, err)
	}
	makeDue(t, db, name)
	if ran, err := RunOnce(context.Background(), db, name, time.Hour, noop); !ran || err != nil {
		t.Fatalf("after the panic: ran %v, err %v", ran, err)
	}
}

func TestARunIsBoundByItsTimeoutPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	ran, err := RunOnce(context.Background(), db, name, time.Hour, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}, WithTimeout(100*time.Millisecond))
	if !ran || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ran %v, err %v", ran, err)
	}
}

func TestALostLockCancelsTheRunPG(t *testing.T) {
	db := openTestDB(t)
	admin := openTestDB(t)
	name := jobName(t, db)
	fastKeep := Option(func(c *config) { c.keepEvery = 100 * time.Millisecond })

	var cause error
	ran, err := RunOnce(context.Background(), db, name, time.Hour, func(ctx context.Context) error {
		// Kill the session that holds the lock, as a database restart would.
		if err := admin.db.Exec(`SELECT pg_terminate_backend(pid) FROM pg_locks
			WHERE locktype = 'advisory' AND granted AND objsubid = 2
			  AND classid::bigint = (hashtext(?)::bigint & 4294967295)
			  AND objid::bigint = (hashtext(?)::bigint & 4294967295)`, lockSpace, name).Error; err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			cause = context.Cause(ctx)
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the run was not cancelled")
		}
	}, fastKeep)
	if !ran || !errors.Is(err, ErrLockLost) || !errors.Is(cause, ErrLockLost) {
		t.Fatalf("ran %v, err %v, cause %v", ran, err, cause)
	}
	// The result still reaches the table through the pool.
	if r := readRow(t, admin, name); r.LastError == nil || !strings.Contains(*r.LastError, "lock connection broke") {
		t.Fatalf("last_error = %v", r.LastError)
	}
}

func TestStartRunsInTheBackgroundPG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	done := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := Start(ctx, db, name, time.Hour, func(context.Context) error { done <- struct{}{}; return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not run")
	}
}

// TestEveryRunIsItsOwnTracePG: the context a run gets carries a request ID
// and a span of its own, so the run's log lines and gRPC calls can be found
// together, and two runs never share them.
func TestEveryRunIsItsOwnTracePG(t *testing.T) {
	db := openTestDB(t)
	name := jobName(t, db)
	// Services install the SDK provider through observability.Init; without
	// one the global provider is a no-op that assigns no trace IDs.
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	var ids, traces []string
	fn := func(ctx context.Context) error {
		ids = append(ids, observability.RequestID(ctx))
		traces = append(traces, trace.SpanContextFromContext(ctx).TraceID().String())
		return nil
	}
	for i := 0; i < 2; i++ {
		if i > 0 {
			makeDue(t, db, name)
		}
		if ran, err := RunOnce(context.Background(), db, name, time.Hour, fn); !ran || err != nil {
			t.Fatalf("run %d: ran=%v err=%v", i, ran, err)
		}
	}
	for i := range ids {
		if observability.ValidRequestID(ids[i]) == "" || traces[i] == (trace.TraceID{}).String() {
			t.Fatalf("run %d has no request ID or trace: id=%q trace=%q", i, ids[i], traces[i])
		}
	}
	if ids[0] == ids[1] || traces[0] == traces[1] {
		t.Errorf("two runs must not share a request ID or a trace: %v %v", ids, traces)
	}
}
