package opsched

import (
	"context"
	"log/slog"
	"time"
)

// Run status values recorded for each execution.
const (
	StatusRunning = "running"
	StatusSuccess = "success"
	StatusFailed  = "failed"
)

// TaskResult is what a task reports on success: a count of what it did (rows pruned, prices
// synced), for logs and hooks, and optional metadata recorded with the run.
type TaskResult struct {
	RowsAffected int64
	Metadata     map[string]any
}

// TaskFunc is a task body. It captures its own dependencies in a closure; the scheduler passes
// only a context (cancelled at the task's timeout or at shutdown) and a logger that already
// carries the task name and run id. A returned error marks the run failed.
type TaskFunc func(ctx context.Context, log *slog.Logger) (TaskResult, error)

// UTCHourWindow restricts a task to the half-open UTC hour range [Start, End): Start is
// inclusive (0 to 23), End exclusive (1 to 24). {Start: 2, End: 6} allows 02:00 to 05:59 UTC.
// A window does not wrap past midnight.
type UTCHourWindow struct {
	Start int
	End   int
}

// Task describes one periodic task.
//
// Interval is required and counts from the end of one run to the start of the next. A zero
// Timeout means no per-run timeout: the run is bounded only by the scheduler's context. The
// timeout is measured in real time, whatever [Clock] the scheduler uses, because it is a
// context deadline. AllowedUTCHours and AllowedWeekday are optional; set both to target, for
// example, "Sunday 04:00 to 05:00 UTC". SkipRunOnStart makes the first run wait one interval
// (or for the window) instead of running as soon as the scheduler starts.
type Task struct {
	Name            string
	Interval        time.Duration
	Timeout         time.Duration
	AllowedUTCHours *UTCHourWindow
	AllowedWeekday  *time.Weekday
	SkipRunOnStart  bool
	Run             TaskFunc
}

// TaskRun is one recorded execution of a task. FinishedAt is the zero time while the run is
// in progress.
type TaskRun struct {
	ID           int64
	Task         string
	Status       string // StatusRunning, StatusSuccess or StatusFailed
	Host         string
	RowsAffected int64
	Error        string
	Metadata     map[string]any
	StartedAt    time.Time
	FinishedAt   time.Time
}

// RunStart is what the scheduler records when a run begins. StartedAt comes from the
// scheduler's [Clock], in UTC.
type RunStart struct {
	Task      string
	Host      string
	StartedAt time.Time
	Metadata  map[string]any
}

// RunFinish is what the scheduler records when a run ends. Metadata is merged into the run's
// existing metadata, with these keys winning. Error is empty on success.
type RunFinish struct {
	Status       string
	RowsAffected int64
	Error        string
	Metadata     map[string]any
	FinishedAt   time.Time
}

// Lock is a held task lock.
type Lock interface {
	// Release frees the lock and anything backing it (for example a database connection
	// that holds an advisory lock). The scheduler calls it exactly once per acquired lock,
	// with a context that is not cancelled by shutdown but carries a short deadline. Calling
	// it again must be harmless and must never free a lock someone else acquired since.
	Release(ctx context.Context) error
}

// Store persists the state the scheduler needs: run history, the disable switch and the
// per-task lock. Implementations must be safe for concurrent use by many goroutines and, for
// a store shared by replicas, by many processes. STORE.md states the full contract, and
// opschedtest.RunStoreConformance checks it.
type Store interface {
	// IsDisabled reports whether a task is switched off, with the reason given. A task the
	// store has never heard of is enabled. The answer must reflect the latest SetDisabled,
	// from any replica, without a restart.
	IsDisabled(ctx context.Context, task string) (disabled bool, reason string, err error)
	// SetDisabled switches a task off (disabled true) or back on. The scheduler never calls
	// it; it is for the application's operators.
	SetDisabled(ctx context.Context, task string, disabled bool, reason string) error
	// AcquireLock tries, without waiting, to take the task's lock. When another holder has it,
	// it returns (nil, false, nil). On success the caller owns the Lock until it calls Release.
	// While one holder has the lock, no other caller, in this process or another, may
	// acquire it. A lock whose holder dies without releasing it must become free.
	AcquireLock(ctx context.Context, task string) (lock Lock, acquired bool, err error)
	// StartRun records a run beginning, with status StatusRunning, and returns its id: unique
	// and non-zero.
	StartRun(ctx context.Context, run RunStart) (id int64, err error)
	// FinishRun records a run's end and merges its metadata into what StartRun recorded.
	FinishRun(ctx context.Context, id int64, run RunFinish) error
	// ListRuns returns a task's most recent runs, newest first by the order StartRun was
	// called. It returns at most limit runs; a non-positive limit means a default of 100.
	ListRuns(ctx context.Context, task string, limit int) ([]TaskRun, error)
}

// DefaultListLimit is the number of runs ListRuns returns for a non-positive limit.
const DefaultListLimit = 100

// SkipReason says why a due run did not happen. The set is closed, so it is safe as a metric
// label.
type SkipReason string

// Reasons a run is skipped.
const (
	SkipOutsideWindow SkipReason = "outside_window" // the task's hour or weekday window is closed
	SkipDisabled      SkipReason = "disabled"       // the store says the task is switched off
	SkipLocked        SkipReason = "locked"         // another holder (usually a replica) has the lock
	SkipStoreError    SkipReason = "store_error"    // the store failed before the task could start
)

// Outcome describes a finished run.
type Outcome struct {
	Task         string
	Status       string // StatusSuccess or StatusFailed
	Duration     time.Duration
	RowsAffected int64
	// Err is the task's error (nil on success). It is unbounded text: log or alert on it, but
	// never use it as a metric label.
	Err error
	// Panicked is true when the task panicked; the panic was recovered and is in Err.
	Panicked bool
	// TimedOut is true when the run's own timeout expired before the task returned an error.
	TimedOut bool
}

// Hooks are optional callbacks for observability. Each one is called synchronously on the
// task's goroutine, so it must be quick, safe for concurrent use and must not panic. Any of
// them may be nil.
type Hooks struct {
	// OnStart is called after the run is recorded and just before the task is called.
	OnStart func(ctx context.Context, task string)
	// OnFinish is called after the task returns, before the result is recorded.
	OnFinish func(ctx context.Context, o Outcome)
	// OnSkip is called when a due run does not happen.
	OnSkip func(ctx context.Context, task string, reason SkipReason)
}

// Clock is the scheduler's source of time. The default is the system clock in UTC;
// opschedtest.Clock is a fake that tests advance by hand.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

// Timer is a one-shot timer made by a [Clock].
type Timer interface {
	// C delivers the time once, when the timer fires.
	C() <-chan time.Time
	// Stop prevents the timer from firing. It reports whether it stopped a pending timer.
	Stop() bool
}

// systemClock is the default Clock: the system clock in UTC.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

func (systemClock) NewTimer(d time.Duration) Timer { return systemTimer{time.NewTimer(d)} }

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time { return s.t.C }
func (s systemTimer) Stop() bool          { return s.t.Stop() }
