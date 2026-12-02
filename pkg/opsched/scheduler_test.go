package opsched_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched"
	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched/opschedtest"
)

// start is a Tuesday, 10:00 UTC.
var start = time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

type skipEvent struct {
	task   string
	reason opsched.SkipReason
}

// recorder collects hook events on channels, so a test can wait for each one.
type recorder struct {
	starts   chan string
	finishes chan opsched.Outcome
	skips    chan skipEvent
}

func newRecorder() *recorder {
	return &recorder{
		starts:   make(chan string, 256),
		finishes: make(chan opsched.Outcome, 256),
		skips:    make(chan skipEvent, 256),
	}
}

func (r *recorder) hooks() opsched.Hooks {
	return opsched.Hooks{
		OnStart:  func(_ context.Context, task string) { r.starts <- task },
		OnFinish: func(_ context.Context, o opsched.Outcome) { r.finishes <- o },
		OnSkip:   func(_ context.Context, task string, why opsched.SkipReason) { r.skips <- skipEvent{task, why} },
	}
}

// next waits up to ten seconds of real time for a value on ch.
func next[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		var zero T
		t.Fatalf("timed out waiting for a %T event", zero)
		return zero
	}
}

// none checks that nothing is waiting on ch.
func none[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected %s: %+v", what, v)
	default:
	}
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newScheduler(t *testing.T, store opsched.Store, clock opsched.Clock, rec *recorder, tasks ...opsched.Task) *opsched.Scheduler {
	t.Helper()
	opts := opsched.Options{Logger: quiet(), Host: "host-a", Clock: clock, RetryDelay: 10 * time.Second, ShutdownTimeout: time.Minute}
	if rec != nil {
		opts.Hooks = rec.hooks()
	}
	s, err := opsched.New(store, tasks, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// runInBackground starts s.Run and returns a stop function that cancels it and returns Run's
// error. The test fails if Run is still running when the test ends.
func runInBackground(t *testing.T, s *opsched.Scheduler) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			err = next(t, done)
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func succeed(rows int64) opsched.TaskFunc {
	return func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
		return opsched.TaskResult{RowsAffected: rows}, nil
	}
}

func lockIsFree(t *testing.T, s opsched.Store, task string) {
	t.Helper()
	l, ok, err := s.AcquireLock(t.Context(), task)
	if err != nil || !ok {
		t.Fatalf("lock for %s is still held (acquired=%v err=%v)", task, ok, err)
	}
	_ = l.Release(t.Context())
}

func TestNew_RefusesBadTasks(t *testing.T) {
	t.Parallel()
	ok := opsched.Task{Name: "prune-sessions", Interval: time.Minute, Run: succeed(0)}
	with := func(f func(*opsched.Task)) []opsched.Task { c := ok; f(&c); return []opsched.Task{c} }
	bad := time.Weekday(7)
	tests := []struct {
		name  string
		tasks []opsched.Task
		want  string
	}{
		{"duplicate names", []opsched.Task{ok, ok}, "duplicate"},
		{"empty name", with(func(t *opsched.Task) { t.Name = "" }), "empty name"},
		{"zero interval", with(func(t *opsched.Task) { t.Interval = 0 }), "interval"},
		{"negative timeout", with(func(t *opsched.Task) { t.Timeout = -time.Second }), "timeout"},
		{"no Run", with(func(t *opsched.Task) { t.Run = nil }), "nil Run"},
		{"empty hour window", with(func(t *opsched.Task) { t.AllowedUTCHours = &opsched.UTCHourWindow{Start: 3, End: 3} }), "hour window"},
		{"hour window past 24", with(func(t *opsched.Task) { t.AllowedUTCHours = &opsched.UTCHourWindow{Start: 22, End: 25} }), "hour window"},
		{"bad weekday", with(func(t *opsched.Task) { t.AllowedWeekday = &bad }), "weekday"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := opsched.New(opsched.NewMemoryStore(), tt.tasks, opsched.Options{Logger: quiet()})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New error = %v, want one mentioning %q", err, tt.want)
			}
		})
	}
	if _, err := opsched.New(nil, []opsched.Task{ok}, opsched.Options{}); err == nil {
		t.Fatal("New accepted a nil store")
	}
	if _, err := opsched.New(opsched.NewMemoryStore(), []opsched.Task{ok}, opsched.Options{}); err != nil {
		t.Fatalf("New refused a good task: %v", err)
	}
}

func TestRunOnce_RecordsTheRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		run        opsched.TaskFunc
		wantStatus string
		wantRows   int64
		wantErr    string
	}{
		{
			name: "success",
			run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
				return opsched.TaskResult{RowsAffected: 7, Metadata: map[string]any{"note": "ok"}}, nil
			},
			wantStatus: opsched.StatusSuccess, wantRows: 7,
		},
		{
			name: "failure",
			run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
				return opsched.TaskResult{}, errors.New("upstream said no")
			},
			wantStatus: opsched.StatusFailed, wantErr: "upstream said no",
		},
		{
			name:       "panic",
			run:        func(context.Context, *slog.Logger) (opsched.TaskResult, error) { panic("boom") },
			wantStatus: opsched.StatusFailed, wantErr: "panic: boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store, rec := opsched.NewMemoryStore(), newRecorder()
			s := newScheduler(t, store, opschedtest.NewClock(start), rec,
				opsched.Task{Name: "sync-prices", Interval: time.Hour, Timeout: time.Minute, Run: tt.run})
			if err := s.RunOnce(t.Context(), ""); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}

			runs, _ := store.ListRuns(t.Context(), "sync-prices", 10)
			if len(runs) != 1 {
				t.Fatalf("%d runs recorded, want 1", len(runs))
			}
			r := runs[0]
			if r.Status != tt.wantStatus || r.RowsAffected != tt.wantRows || r.Error != tt.wantErr {
				t.Fatalf("run = %+v, want status %s rows %d error %q", r, tt.wantStatus, tt.wantRows, tt.wantErr)
			}
			if r.Host != "host-a" || !r.StartedAt.Equal(start) || !r.FinishedAt.Equal(start) {
				t.Fatalf("run host/times = %s %v %v, want host-a and the clock's time", r.Host, r.StartedAt, r.FinishedAt)
			}
			if r.Metadata["interval_seconds"] != int64(3600) || r.Metadata["duration_ms"] == nil {
				t.Fatalf("metadata = %v, want interval_seconds and duration_ms", r.Metadata)
			}
			if tt.name == "success" && r.Metadata["note"] != "ok" {
				t.Fatalf("task metadata not merged: %v", r.Metadata)
			}

			if got := next(t, rec.starts); got != "sync-prices" {
				t.Fatalf("OnStart(%q)", got)
			}
			o := next(t, rec.finishes)
			if o.Status != tt.wantStatus || o.RowsAffected != tt.wantRows || o.Panicked != (tt.name == "panic") {
				t.Fatalf("OnFinish(%+v)", o)
			}
			lockIsFree(t, store, "sync-prices")
		})
	}
}

func TestRunOnce_TimeoutCancelsTheTask(t *testing.T) {
	t.Parallel()
	store, rec := opsched.NewMemoryStore(), newRecorder()
	s := newScheduler(t, store, opschedtest.NewClock(start), rec, opsched.Task{
		Name: "sync-prices", Interval: time.Hour, Timeout: 5 * time.Millisecond,
		Run: func(ctx context.Context, _ *slog.Logger) (opsched.TaskResult, error) {
			<-ctx.Done()
			return opsched.TaskResult{}, ctx.Err()
		},
	})
	if err := s.RunOnce(t.Context(), "sync-prices"); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	o := next(t, rec.finishes)
	if !o.TimedOut || o.Status != opsched.StatusFailed || !errors.Is(o.Err, context.DeadlineExceeded) {
		t.Fatalf("outcome = %+v, want a timed-out failure wrapping DeadlineExceeded", o)
	}
	runs, _ := store.ListRuns(t.Context(), "sync-prices", 1)
	if !strings.Contains(runs[0].Error, "timed out after 5ms") {
		t.Fatalf("recorded error = %q", runs[0].Error)
	}
	lockIsFree(t, store, "sync-prices")
}

func TestRunOnce_SkipsAndNames(t *testing.T) {
	t.Parallel()
	sunday := time.Sunday
	tests := []struct {
		name     string
		task     opsched.Task
		setup    func(t *testing.T, s opsched.Store)
		wantSkip opsched.SkipReason
	}{
		{"outside its hours", opsched.Task{AllowedUTCHours: &opsched.UTCHourWindow{Start: 2, End: 6}}, nil, opsched.SkipOutsideWindow},
		{"wrong weekday", opsched.Task{AllowedWeekday: &sunday}, nil, opsched.SkipOutsideWindow},
		{"disabled", opsched.Task{}, func(t *testing.T, s opsched.Store) {
			_ = s.SetDisabled(t.Context(), "prune-sessions", true, "maintenance")
		}, opsched.SkipDisabled},
		{"locked elsewhere", opsched.Task{}, func(t *testing.T, s opsched.Store) {
			if _, ok, _ := s.AcquireLock(t.Context(), "prune-sessions"); !ok {
				t.Fatal("setup: could not take the lock")
			}
		}, opsched.SkipLocked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store, rec := opsched.NewMemoryStore(), newRecorder()
			if tt.setup != nil {
				tt.setup(t, store)
			}
			task := tt.task
			task.Name, task.Interval = "prune-sessions", time.Hour
			var ran atomic.Bool
			task.Run = func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
				ran.Store(true)
				return opsched.TaskResult{}, nil
			}
			s := newScheduler(t, store, opschedtest.NewClock(start), rec, task)
			if err := s.RunOnce(t.Context(), ""); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if ran.Load() {
				t.Fatal("the task ran")
			}
			if got := next(t, rec.skips); got.reason != tt.wantSkip {
				t.Fatalf("skip reason %q, want %q", got.reason, tt.wantSkip)
			}
			if runs, _ := store.ListRuns(t.Context(), "prune-sessions", 10); len(runs) != 0 {
				t.Fatalf("a skipped run was recorded: %+v", runs)
			}
		})
	}

	t.Run("unknown name", func(t *testing.T) {
		t.Parallel()
		s := newScheduler(t, opsched.NewMemoryStore(), nil, nil, opsched.Task{Name: "a", Interval: time.Hour, Run: succeed(0)})
		if err := s.RunOnce(t.Context(), "b"); !errors.Is(err, opsched.ErrUnknownTask) {
			t.Fatalf("RunOnce(unknown) = %v, want ErrUnknownTask", err)
		}
	})
	t.Run("only the named task", func(t *testing.T) {
		t.Parallel()
		store := opsched.NewMemoryStore()
		s := newScheduler(t, store, nil, nil,
			opsched.Task{Name: "a", Interval: time.Hour, Run: succeed(0)},
			opsched.Task{Name: "b", Interval: time.Hour, Run: succeed(0)})
		if err := s.RunOnce(t.Context(), "b"); err != nil {
			t.Fatal(err)
		}
		a, _ := store.ListRuns(t.Context(), "a", 10)
		b, _ := store.ListRuns(t.Context(), "b", 10)
		if len(a) != 0 || len(b) != 1 {
			t.Fatalf("runs: a=%d b=%d, want 0 and 1", len(a), len(b))
		}
	})
}

// Two replicas share one store: whichever gets the lock runs, the other skips, and the task is
// never running twice at once.
func TestRun_TwoSchedulersNeverRunATaskAtOnce(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	var inFlight, maxInFlight atomic.Int32
	gate := make(chan struct{})
	var first atomic.Bool
	task := opsched.Task{Name: "prune-sessions", Interval: time.Minute, Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		raiseTo(&maxInFlight, n)
		if first.CompareAndSwap(false, true) {
			<-gate // hold the first run so the other replica must find the lock taken
		}
		time.Sleep(time.Millisecond)
		return opsched.TaskResult{}, nil
	}}
	stopA := runInBackground(t, newScheduler(t, store, clock, rec, task))
	stopB := runInBackground(t, newScheduler(t, store, clock, rec, task))

	next(t, rec.starts)
	if got := next(t, rec.skips); got.reason != opsched.SkipLocked {
		t.Fatalf("the second replica skipped for %q, want locked", got.reason)
	}
	close(gate)
	next(t, rec.finishes)
	starts := 1

	for range 20 {
		clock.WaitForTimers(t, 2)
		clock.Advance(time.Minute)
	}
	clock.WaitForTimers(t, 2)
	if err := errors.Join(stopA(), stopB()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for len(rec.starts) > 0 {
		<-rec.starts
		starts++
	}
	if m := maxInFlight.Load(); m != 1 {
		t.Fatalf("the task ran %d times at once", m)
	}
	runs, _ := store.ListRuns(t.Context(), "prune-sessions", 1000)
	if len(runs) != starts || starts < 21 {
		t.Fatalf("%d runs recorded for %d starts, want equal and at least one per tick (21)", len(runs), starts)
	}
}

// raiseTo sets v to n if n is larger.
func raiseTo(v *atomic.Int32, n int32) {
	for {
		m := v.Load()
		if n <= m || v.CompareAndSwap(m, n) {
			return
		}
	}
}

func TestRun_DisableTakesEffectWithoutRestart(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	stop := runInBackground(t, newScheduler(t, store, clock, rec,
		opsched.Task{Name: "sync-prices", Interval: time.Minute, Run: succeed(1)}))

	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	if err := store.SetDisabled(t.Context(), "sync-prices", true, "upstream outage"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if got := next(t, rec.skips); got.reason != opsched.SkipDisabled {
		t.Fatalf("skip reason %q, want disabled", got.reason)
	}
	clock.WaitForTimers(t, 1)
	if err := store.SetDisabled(t.Context(), "sync-prices", false, ""); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if runs, _ := store.ListRuns(t.Context(), "sync-prices", 10); len(runs) != 2 {
		t.Fatalf("%d runs, want 2 (before disabling and after re-enabling)", len(runs))
	}
}

func TestRun_ShutdownWaitsForARunningTask(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	stop := runInBackground(t, newScheduler(t, store, clock, rec, opsched.Task{
		Name: "sync-prices", Interval: time.Hour,
		Run: func(ctx context.Context, _ *slog.Logger) (opsched.TaskResult, error) {
			<-ctx.Done() // a well-behaved task returns when cancelled
			return opsched.TaskResult{}, ctx.Err()
		},
	}))
	next(t, rec.starts)
	if err := stop(); err != nil {
		t.Fatalf("Run = %v, want a clean shutdown", err)
	}
	runs, _ := store.ListRuns(t.Context(), "sync-prices", 10)
	if len(runs) != 1 || runs[0].Status != opsched.StatusFailed || !strings.Contains(runs[0].Error, "context canceled") || runs[0].FinishedAt.IsZero() {
		t.Fatalf("interrupted run = %+v, want a finished, failed run", runs)
	}
	if o := next(t, rec.finishes); o.TimedOut {
		t.Fatal("a shutdown is not a timeout")
	}
	lockIsFree(t, store, "sync-prices")
}

func TestRun_ShutdownGivesUpAfterItsTimeout(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	release := make(chan struct{})
	s := newScheduler(t, store, clock, rec, opsched.Task{
		Name: "stuck-export", Interval: time.Hour,
		Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
			<-release // ignores its context
			return opsched.TaskResult{}, nil
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	next(t, rec.starts)
	cancel()
	clock.WaitForTimers(t, 1) // the shutdown timer
	clock.Advance(time.Minute)
	err := next(t, done)
	if !errors.Is(err, opsched.ErrShutdownTimeout) || !strings.Contains(err.Error(), "stuck-export") {
		t.Fatalf("Run = %v, want ErrShutdownTimeout naming the task", err)
	}
	mustBeHeld(t, store, "stuck-export")
	close(release)
	next(t, rec.finishes) // the run still records and releases once it returns
	// OnFinish comes just before the result is written and the lock released, on the task's
	// goroutine, which nothing waits for any more: poll briefly for the release.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if l, ok, _ := store.AcquireLock(t.Context(), "stuck-export"); ok {
			_ = l.Release(t.Context())
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock still held 5s after the stuck task returned")
		}
	}
	if runs, _ := store.ListRuns(t.Context(), "stuck-export", 1); runs[0].Status != opsched.StatusSuccess {
		t.Fatalf("late run recorded as %+v", runs[0])
	}
}

func mustBeHeld(t *testing.T, s opsched.Store, task string) {
	t.Helper()
	if l, ok, _ := s.AcquireLock(t.Context(), task); ok {
		_ = l.Release(t.Context())
		t.Fatalf("lock for %s is free while its task still runs", task)
	}
}

func TestRun_SlowTaskDoesNotDelayOthers(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	gate := make(chan struct{})
	stop := runInBackground(t, newScheduler(t, store, clock, rec,
		opsched.Task{Name: "slow-export", Interval: time.Minute, Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
			<-gate
			return opsched.TaskResult{}, nil
		}},
		opsched.Task{Name: "prune-sessions", Interval: time.Minute, Run: succeed(0)},
	))
	for i := range 5 {
		if o := next(t, rec.finishes); o.Task != "prune-sessions" {
			t.Fatalf("finish %d was %s while slow-export is stuck", i, o.Task)
		}
		clock.WaitForTimers(t, 1)
		clock.Advance(time.Minute)
	}
	next(t, rec.finishes)
	close(gate)
	if o := next(t, rec.finishes); o.Task != "slow-export" {
		t.Fatalf("finished %s, want slow-export", o.Task)
	}
	clock.WaitForTimers(t, 2)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// A run longer than the interval is followed by one run an interval after it ends: no overlap
// and no burst of missed runs.
func TestRun_OverrunNeitherOverlapsNorCatchesUp(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	gate := make(chan struct{})
	var calls atomic.Int32
	stop := runInBackground(t, newScheduler(t, store, clock, rec, opsched.Task{
		Name: "sync-prices", Interval: time.Minute,
		Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
			if calls.Add(1) == 1 {
				<-gate
			}
			return opsched.TaskResult{}, nil
		},
	}))
	next(t, rec.starts)
	clock.Advance(5 * time.Minute) // five intervals pass during the first run
	close(gate)
	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	none(t, rec.starts, "start while waiting")

	clock.Advance(59 * time.Second)
	if clock.Pending() != 1 {
		t.Fatal("the next run fired before an interval had passed since the overrun ended")
	}
	none(t, rec.starts, "catch-up run")
	clock.Advance(time.Second)
	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d runs, want 2", n)
	}
}

func TestRun_SkipRunOnStartWaitsAnInterval(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	stop := runInBackground(t, newScheduler(t, store, clock, rec,
		opsched.Task{Name: "sync-prices", Interval: time.Hour, SkipRunOnStart: true, Run: succeed(0)}))
	clock.WaitForTimers(t, 1)
	none(t, rec.starts, "start before the first interval")
	clock.Advance(time.Hour)
	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRun_PanickingTaskKeepsTheSchedulerGoing(t *testing.T) {
	t.Parallel()
	store, clock, rec := opsched.NewMemoryStore(), opschedtest.NewClock(start), newRecorder()
	stop := runInBackground(t, newScheduler(t, store, clock, rec, opsched.Task{
		Name: "sync-prices", Interval: time.Minute,
		Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) { panic("nil map") },
	}))
	for range 3 {
		if o := next(t, rec.finishes); !o.Panicked {
			t.Fatalf("outcome %+v, want a recovered panic", o)
		}
		clock.WaitForTimers(t, 1)
		lockIsFree(t, store, "sync-prices")
		clock.Advance(time.Minute)
	}
	next(t, rec.finishes)
	clock.WaitForTimers(t, 1)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRun_CalledTwice(t *testing.T) {
	t.Parallel()
	rec := newRecorder()
	s := newScheduler(t, opsched.NewMemoryStore(), opschedtest.NewClock(start), rec,
		opsched.Task{Name: "sync-prices", Interval: time.Hour, Run: succeed(0)})
	stop := runInBackground(t, s)
	next(t, rec.starts) // the first Run is under way
	if err := s.Run(t.Context()); err == nil {
		t.Fatal("a second Run was accepted")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// faultyStore wraps a MemoryStore and breaks one step.
type faultyStore struct {
	*opsched.MemoryStore
	fault string
}

var errStore = errors.New("store unreachable")

func (f *faultyStore) IsDisabled(ctx context.Context, task string) (bool, string, error) {
	if f.fault == "disable" {
		return false, "", errStore
	}
	return f.MemoryStore.IsDisabled(ctx, task)
}

func (f *faultyStore) AcquireLock(ctx context.Context, task string) (opsched.Lock, bool, error) {
	switch f.fault {
	case "lock":
		return nil, false, errStore
	case "lock-without-lock":
		return nil, true, nil
	case "lock-with-error":
		l, _, _ := f.MemoryStore.AcquireLock(ctx, task)
		return l, true, errStore
	}
	return f.MemoryStore.AcquireLock(ctx, task)
}

func (f *faultyStore) StartRun(ctx context.Context, r opsched.RunStart) (int64, error) {
	if f.fault == "start" {
		return 0, errStore
	}
	return f.MemoryStore.StartRun(ctx, r)
}

// A store failure skips the run (a task never runs without its lock), leaves no lock behind,
// and is retried after RetryDelay rather than a full interval.
func TestRun_StoreFailureSkipsAndRetriesSooner(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"disable", "lock", "lock-without-lock", "lock-with-error", "start"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			store := &faultyStore{MemoryStore: opsched.NewMemoryStore(), fault: fault}
			clock, rec := opschedtest.NewClock(start), newRecorder()
			var ran atomic.Bool
			stop := runInBackground(t, newScheduler(t, store, clock, rec, opsched.Task{
				Name: "sync-prices", Interval: time.Hour,
				Run: func(context.Context, *slog.Logger) (opsched.TaskResult, error) {
					ran.Store(true)
					return opsched.TaskResult{}, nil
				},
			}))
			for range 2 {
				if got := next(t, rec.skips); got.reason != opsched.SkipStoreError {
					t.Fatalf("skip reason %q, want store_error", got.reason)
				}
				clock.WaitForTimers(t, 1)
				lockIsFree(t, store.MemoryStore, "sync-prices")
				clock.Advance(10 * time.Second) // RetryDelay, not the hour-long interval
			}
			next(t, rec.skips)
			clock.WaitForTimers(t, 1)
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if ran.Load() {
				t.Fatal("the task ran although the store failed")
			}
		})
	}
}
