package opsched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults for [Options].
const (
	DefaultShutdownTimeout = 30 * time.Second
	DefaultRetryDelay      = time.Minute
)

// cleanupTimeout bounds the lock release and the final run write, which run on a context that
// ignores cancellation so they still happen during shutdown.
const cleanupTimeout = 5 * time.Second

// ErrShutdownTimeout is returned by [Scheduler.Run] when running tasks did not return within
// [Options].ShutdownTimeout of the context being cancelled.
var ErrShutdownTimeout = errors.New("opsched: tasks still running at shutdown timeout")

// ErrUnknownTask is returned by [Scheduler.RunOnce] for a task name the scheduler does not have.
var ErrUnknownTask = errors.New("opsched: unknown task")

// Options tunes a [Scheduler]. Every field is optional.
type Options struct {
	// Logger receives the scheduler's logs. Nil uses slog.Default().
	Logger *slog.Logger
	// Host is recorded with every run. Empty uses the OS hostname.
	Host string
	// Clock is the source of time for scheduling and for the times recorded with runs. Nil
	// uses the system clock in UTC.
	Clock Clock
	// Hooks are observability callbacks.
	Hooks Hooks
	// ShutdownTimeout bounds how long Run waits for running tasks once its context is
	// cancelled. Zero uses DefaultShutdownTimeout.
	ShutdownTimeout time.Duration
	// RetryDelay is how soon a task is tried again after a store error, when that is sooner
	// than its next regular run. Zero uses DefaultRetryDelay.
	RetryDelay time.Duration
}

// Scheduler runs a fixed set of tasks over a [Store]. Build one with [New].
type Scheduler struct {
	store    Store
	log      *slog.Logger
	host     string
	clock    Clock
	hooks    Hooks
	shutdown time.Duration
	retry    time.Duration
	tasks    []Task

	started atomic.Bool
	mu      sync.Mutex
	running map[string]bool // tasks mid-run, for the shutdown error
}

// New validates tasks and builds a Scheduler. Every task needs a unique, non-empty name, a
// positive interval, a non-negative timeout, a Run function, and windows inside their ranges.
func New(store Store, tasks []Task, opts Options) (*Scheduler, error) {
	if store == nil {
		return nil, errors.New("opsched: nil store")
	}
	seen := make(map[string]bool, len(tasks))
	for i, t := range tasks {
		if err := validate(t); err != nil {
			return nil, fmt.Errorf("opsched: task %d (%q): %w", i, t.Name, err)
		}
		if seen[t.Name] {
			return nil, fmt.Errorf("opsched: duplicate task name %q", t.Name)
		}
		seen[t.Name] = true
	}
	if opts.ShutdownTimeout < 0 || opts.RetryDelay < 0 {
		return nil, errors.New("opsched: negative ShutdownTimeout or RetryDelay")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Host == "" {
		opts.Host, _ = os.Hostname()
	}
	if opts.Clock == nil {
		opts.Clock = systemClock{}
	}
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = DefaultShutdownTimeout
	}
	if opts.RetryDelay == 0 {
		opts.RetryDelay = DefaultRetryDelay
	}
	return &Scheduler{
		store:    store,
		log:      opts.Logger,
		host:     opts.Host,
		clock:    opts.Clock,
		hooks:    opts.Hooks,
		shutdown: opts.ShutdownTimeout,
		retry:    opts.RetryDelay,
		tasks:    slices.Clone(tasks),
		running:  map[string]bool{},
	}, nil
}

func validate(t Task) error {
	switch {
	case t.Name == "":
		return errors.New("empty name")
	case t.Interval <= 0:
		return errors.New("interval must be positive")
	case t.Timeout < 0:
		return errors.New("negative timeout")
	case t.Run == nil:
		return errors.New("nil Run")
	}
	if w := t.AllowedUTCHours; w != nil && (w.Start < 0 || w.End > 24 || w.Start >= w.End) {
		return fmt.Errorf("hour window [%d, %d) must satisfy 0 <= start < end <= 24", w.Start, w.End)
	}
	if wd := t.AllowedWeekday; wd != nil && (*wd < time.Sunday || *wd > time.Saturday) {
		return fmt.Errorf("invalid weekday %d", *wd)
	}
	return nil
}

// Run starts every task on its own goroutine and blocks until ctx is cancelled. It then
// cancels the running tasks and waits up to the shutdown timeout for them to return, returning
// nil when they all did and an error wrapping [ErrShutdownTimeout] when some did not. A task
// still running after that keeps its lock until it returns or the process exits. Run may be
// called once.
func (s *Scheduler) Run(ctx context.Context) error {
	if !s.started.CompareAndSwap(false, true) {
		return errors.New("opsched: Run called twice")
	}
	var wg sync.WaitGroup
	for _, t := range s.tasks {
		wg.Go(func() { s.loop(ctx, t) })
	}
	<-ctx.Done()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := s.clock.NewTimer(s.shutdown)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C():
		s.mu.Lock()
		names := slices.Sorted(maps.Keys(s.running))
		s.mu.Unlock()
		s.log.ErrorContext(context.WithoutCancel(ctx), "opsched: tasks still running at shutdown timeout",
			"tasks", names, "timeout", s.shutdown)
		return fmt.Errorf("%w: %v", ErrShutdownTimeout, names)
	}
}

// RunOnce runs tasks once each, one after another, through the same lifecycle as Run (window,
// disable switch, lock, recorded result), and returns. An empty name runs every task;
// otherwise only the named one runs, and an unknown name returns [ErrUnknownTask].
func (s *Scheduler) RunOnce(ctx context.Context, name string) error {
	if name != "" && !slices.ContainsFunc(s.tasks, func(t Task) bool { return t.Name == name }) {
		return fmt.Errorf("%w: %q", ErrUnknownTask, name)
	}
	for _, t := range s.tasks {
		if name == "" || t.Name == name {
			s.runTask(ctx, t)
		}
	}
	return nil
}

func (s *Scheduler) loop(ctx context.Context, t Task) {
	var wait time.Duration
	if t.SkipRunOnStart {
		wait = nextWaitFrom(t, s.clock.Now())
	}
	for {
		if wait > 0 {
			timer := s.clock.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C():
			}
		}
		if ctx.Err() != nil {
			return
		}
		storeFailed := s.runTask(ctx, t)
		wait = nextWaitFrom(t, s.clock.Now())
		if storeFailed {
			wait = min(wait, s.retry)
		}
	}
}

// runTask takes one task through its lifecycle. It reports whether the store failed before
// the task could start, so the loop can try again sooner.
func (s *Scheduler) runTask(ctx context.Context, t Task) (storeFailed bool) {
	log := s.log.With("task", t.Name)

	if !inWindow(t, s.clock.Now()) {
		log.DebugContext(ctx, "opsched: skipping task outside its window")
		s.skip(ctx, t.Name, SkipOutsideWindow)
		return false
	}

	disabled, reason, err := s.store.IsDisabled(ctx, t.Name)
	if err != nil {
		log.ErrorContext(ctx, "opsched: reading the disable switch failed", "err", err)
		s.skip(ctx, t.Name, SkipStoreError)
		return true
	}
	if disabled {
		log.InfoContext(ctx, "opsched: skipping disabled task", "reason", reason)
		s.skip(ctx, t.Name, SkipDisabled)
		return false
	}

	lock, acquired, err := s.store.AcquireLock(ctx, t.Name)
	if err != nil || !acquired || lock == nil {
		if lock != nil {
			s.release(ctx, log, lock) // the store broke its contract; never leave a lock behind
		}
		switch {
		case err != nil:
			log.ErrorContext(ctx, "opsched: acquiring the task lock failed", "err", err)
		case acquired:
			log.ErrorContext(ctx, "opsched: store reported a lock acquired but returned none")
		default:
			log.InfoContext(ctx, "opsched: skipping task; lock held elsewhere")
			s.skip(ctx, t.Name, SkipLocked)
			return false
		}
		s.skip(ctx, t.Name, SkipStoreError)
		return true
	}
	defer s.release(ctx, log, lock)

	runID, err := s.store.StartRun(ctx, RunStart{
		Task:      t.Name,
		Host:      s.host,
		StartedAt: s.clock.Now().UTC(),
		Metadata: map[string]any{
			"interval_seconds": int64(t.Interval.Seconds()),
			"timeout_seconds":  int64(t.Timeout.Seconds()),
		},
	})
	if err != nil {
		log.ErrorContext(ctx, "opsched: recording the run start failed", "err", err)
		s.skip(ctx, t.Name, SkipStoreError)
		return true
	}
	log = log.With("run_id", runID)

	s.setRunning(t.Name, true)
	defer s.setRunning(t.Name, false)
	if s.hooks.OnStart != nil {
		s.hooks.OnStart(ctx, t.Name)
	}

	start := s.clock.Now()
	c := s.call(ctx, t, log)
	result, runErr := c.res, c.err
	end := s.clock.Now()
	duration := end.Sub(start)

	o := Outcome{
		Task:         t.Name,
		Status:       StatusSuccess,
		Duration:     duration,
		RowsAffected: result.RowsAffected,
		Err:          runErr,
		Panicked:     c.panicked,
		TimedOut:     c.timedOut,
	}
	errText := ""
	if runErr != nil {
		o.Status = StatusFailed
		errText = runErr.Error()
		log.ErrorContext(ctx, "opsched: task failed", "err", runErr, "duration_ms", duration.Milliseconds(),
			"panicked", c.panicked, "timed_out", c.timedOut)
	} else {
		log.InfoContext(ctx, "opsched: task completed", "rows_affected", result.RowsAffected,
			"duration_ms", duration.Milliseconds())
	}
	if s.hooks.OnFinish != nil {
		s.hooks.OnFinish(ctx, o)
	}

	meta := map[string]any{"duration_ms": duration.Milliseconds()}
	maps.Copy(meta, result.Metadata)
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.store.FinishRun(finishCtx, runID, RunFinish{
		Status:       o.Status,
		RowsAffected: result.RowsAffected,
		Error:        errText,
		Metadata:     meta,
		FinishedAt:   end.UTC(),
	}); err != nil {
		log.ErrorContext(finishCtx, "opsched: recording the run result failed", "err", err)
	}
	return false
}

// callResult is what one call of a task body produced.
type callResult struct {
	res      TaskResult
	err      error
	panicked bool
	timedOut bool
}

// call runs the task body with its timeout, turning a panic into an error.
func (s *Scheduler) call(ctx context.Context, t Task, log *slog.Logger) (out callResult) {
	runCtx := ctx
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}
	defer func() {
		if r := recover(); r != nil {
			out = callResult{err: fmt.Errorf("panic: %v", r), panicked: true}
			log.ErrorContext(ctx, "opsched: task panicked", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
		if out.err != nil && ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			out.timedOut = true
			out.err = fmt.Errorf("timed out after %s: %w", t.Timeout, out.err)
		}
	}()
	out.res, out.err = t.Run(runCtx, log)
	return out
}

func (s *Scheduler) release(ctx context.Context, log *slog.Logger, lock Lock) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := lock.Release(releaseCtx); err != nil {
		log.ErrorContext(releaseCtx, "opsched: releasing the task lock failed", "err", err)
	}
}

func (s *Scheduler) skip(ctx context.Context, task string, reason SkipReason) {
	if s.hooks.OnSkip != nil {
		s.hooks.OnSkip(ctx, task, reason)
	}
}

func (s *Scheduler) setRunning(task string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.running[task] = true
	} else {
		delete(s.running, task)
	}
}
