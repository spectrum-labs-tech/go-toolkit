package opsched_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched"
)

// Two tasks over the in-memory store: run each once, switch one off, and read the history.
func Example() {
	ctx := context.Background()
	store := opsched.NewMemoryStore()

	tasks := []opsched.Task{
		{
			Name:     "prune-sessions",
			Interval: time.Hour,
			Timeout:  5 * time.Minute,
			Run: func(ctx context.Context, log *slog.Logger) (opsched.TaskResult, error) {
				// Delete expired sessions here, through whatever the closure captured.
				return opsched.TaskResult{RowsAffected: 12}, nil
			},
		},
		{
			Name:     "sync-prices",
			Interval: 15 * time.Minute,
			Timeout:  time.Minute,
			Run: func(ctx context.Context, log *slog.Logger) (opsched.TaskResult, error) {
				return opsched.TaskResult{}, fmt.Errorf("price feed returned 503")
			},
		},
	}

	sched, err := opsched.New(store, tasks, opsched.Options{
		Logger: slog.New(slog.DiscardHandler),
		Hooks: opsched.Hooks{
			OnFinish: func(_ context.Context, o opsched.Outcome) {
				fmt.Printf("finished %s: %s, %d rows\n", o.Task, o.Status, o.RowsAffected)
			},
			OnSkip: func(_ context.Context, task string, why opsched.SkipReason) {
				fmt.Printf("skipped %s: %s\n", task, why)
			},
		},
	})
	if err != nil {
		fmt.Println(err)
		return
	}

	_ = sched.RunOnce(ctx, "") // every task, once

	// An operator switches a task off; the next due run is skipped, with no restart.
	_ = store.SetDisabled(ctx, "sync-prices", true, "feed outage")
	_ = sched.RunOnce(ctx, "sync-prices")

	runs, _ := store.ListRuns(ctx, "sync-prices", 10)
	for _, r := range runs {
		fmt.Printf("history %s: %s %q\n", r.Task, r.Status, r.Error)
	}

	// Output:
	// finished prune-sessions: success, 12 rows
	// finished sync-prices: failed, 0 rows
	// skipped sync-prices: disabled
	// history sync-prices: failed "price feed returned 503"
}

// The long-running form: Run blocks until a signal cancels its context, then waits for running
// tasks to return.
func ExampleScheduler_Run() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sched, err := opsched.New(opsched.NewMemoryStore(), []opsched.Task{{
		Name:     "prune-sessions",
		Interval: time.Hour,
		Run: func(ctx context.Context, log *slog.Logger) (opsched.TaskResult, error) {
			return opsched.TaskResult{}, nil
		},
	}}, opsched.Options{ShutdownTimeout: 20 * time.Second})
	if err != nil {
		slog.ErrorContext(ctx, "scheduler", "err", err)
		return
	}
	if err := sched.Run(ctx); err != nil {
		slog.ErrorContext(ctx, "scheduler shutdown", "err", err)
	}
}
