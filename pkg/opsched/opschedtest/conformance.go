// Package opschedtest helps test code built on opsched: RunStoreConformance holds any
// opsched.Store to the contract the scheduler relies on, and Clock is a fake clock that tests
// advance by hand.
//
// The conformance suite is safe on a shared, dirty database: every check uses task names with
// a random suffix, and every store query is keyed by task name, so it needs no truncation and
// leaves its rows behind. Its subtests run in parallel.
package opschedtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched"
)

// Config tells RunStoreConformance how to build and exercise a store.
type Config struct {
	// NewStore returns a store to test. Required. Calls may share backing state (one database
	// for the whole suite is fine).
	NewStore func(t *testing.T) opsched.Store
	// Peer returns a second handle on the same backing state as s, the way another replica
	// would see it: for a database store, a separate connection pool. The lock and visibility
	// checks run across s and its peer. Nil uses s itself, which is right for MemoryStore.
	Peer func(t *testing.T, s opsched.Store) opsched.Store
	// Crash abandons a held lock the way a dying process would, without calling Release: for
	// a database store, close the connection that holds it. The suite then expects the lock to
	// become free within ten seconds. Nil skips that check (a process-local store's locks die
	// with the process).
	Crash func(t *testing.T, l opsched.Lock)
}

// RunStoreConformance checks a store against every promise the scheduler relies on:
//
//   - the disable switch: off by default, set and cleared with a reason, per task, and seen at
//     once by another handle (no restart, no cache);
//   - the lock: exclusive per task across handles, including under concurrent attempts and
//     churn; independent between tasks; free again after Release; still held after the
//     context used to acquire it is cancelled; released by a context that ignores
//     cancellation; a second Release never frees someone else's lock; free after a crash
//     (with Config.Crash);
//   - run history: a running row with host, start time and metadata; a finish that records
//     status, count, error and time and merges metadata; newest first by start order even
//     when start times tie; the limit and its default of opsched.DefaultListLimit; runs of
//     other tasks excluded; unique ids under concurrent starts from several handles.
func RunStoreConformance(t *testing.T, cfg Config) {
	t.Helper()
	if cfg.NewStore == nil {
		t.Fatal("opschedtest: Config.NewStore is required")
	}
	pair := func(t *testing.T) (opsched.Store, opsched.Store) {
		s := cfg.NewStore(t)
		if cfg.Peer == nil {
			return s, s
		}
		return s, cfg.Peer(t, s)
	}
	checks := []struct {
		name string
		fn   func(t *testing.T, a, b opsched.Store)
	}{
		{"DisableSwitch", testDisable},
		{"LockExclusive", testLockExclusive},
		{"LockConcurrentAttempts", testLockConcurrent},
		{"LockChurn", testLockChurn},
		{"LockSurvivesCancelledAcquireContext", testLockAcquireCtx},
		{"LockSecondReleaseIsHarmless", testLockDoubleRelease},
		{"RunLifecycle", testRunLifecycle},
		{"RunOrderAndLimit", testRunOrder},
		{"RunDefaultLimit", testRunDefaultLimit},
		{"RunIDsUniqueUnderConcurrency", testRunIDs},
	}
	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			a, b := pair(t)
			c.fn(t, a, b)
		})
	}
	t.Run("LockFreedAfterCrash", func(t *testing.T) {
		if cfg.Crash == nil {
			t.Skip("Config.Crash not set")
		}
		t.Parallel()
		a, b := pair(t)
		testLockCrash(t, a, b, cfg.Crash)
	})
}

// name returns a task name unique to this run of this test.
func name(t *testing.T, prefix string) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

func mustAcquire(t *testing.T, s opsched.Store, task string) opsched.Lock {
	t.Helper()
	l, ok, err := s.AcquireLock(t.Context(), task)
	if err != nil || !ok || l == nil {
		t.Fatalf("AcquireLock(%s): lock=%v acquired=%v err=%v, want a lock", task, l, ok, err)
	}
	return l
}

func mustNotAcquire(t *testing.T, s opsched.Store, task, why string) {
	t.Helper()
	l, ok, err := s.AcquireLock(t.Context(), task)
	if err != nil {
		t.Fatalf("AcquireLock(%s) while %s: %v, want (nil, false, nil)", task, why, err)
	}
	if ok || l != nil {
		if l != nil {
			_ = l.Release(t.Context())
		}
		t.Fatalf("AcquireLock(%s) succeeded while %s", task, why)
	}
}

func mustRelease(t *testing.T, l opsched.Lock) {
	t.Helper()
	if err := l.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func testDisable(t *testing.T, a, b opsched.Store) {
	ctx := t.Context()
	task, other := name(t, "prune-sessions"), name(t, "sync-prices")

	if d, _, err := a.IsDisabled(ctx, task); err != nil || d {
		t.Fatalf("fresh task: disabled=%v err=%v, want enabled", d, err)
	}
	if err := a.SetDisabled(ctx, task, true, "maintenance"); err != nil {
		t.Fatalf("SetDisabled(true): %v", err)
	}
	d, reason, err := b.IsDisabled(ctx, task)
	if err != nil || !d || reason != "maintenance" {
		t.Fatalf("after disabling, peer reads disabled=%v reason=%q err=%v, want true/maintenance", d, reason, err)
	}
	if d, _, err := b.IsDisabled(ctx, other); err != nil || d {
		t.Fatalf("disabling one task disabled another: disabled=%v err=%v", d, err)
	}
	if err := b.SetDisabled(ctx, task, true, "still broken"); err != nil {
		t.Fatalf("SetDisabled again: %v", err)
	}
	if _, reason, _ := a.IsDisabled(ctx, task); reason != "still broken" {
		t.Fatalf("reason after a second disable = %q, want the new one", reason)
	}
	if err := b.SetDisabled(ctx, task, false, ""); err != nil {
		t.Fatalf("SetDisabled(false): %v", err)
	}
	if d, _, err := a.IsDisabled(ctx, task); err != nil || d {
		t.Fatalf("after re-enabling: disabled=%v err=%v, want enabled", d, err)
	}
}

func testLockExclusive(t *testing.T, a, b opsched.Store) {
	task, other := name(t, "prune-sessions"), name(t, "sync-prices")

	l := mustAcquire(t, a, task)
	mustNotAcquire(t, a, task, "held by the same handle")
	mustNotAcquire(t, b, task, "held by another handle")

	lo := mustAcquire(t, b, other) // another task's lock is independent
	mustRelease(t, lo)

	mustRelease(t, l)
	l2 := mustAcquire(t, b, task)
	mustNotAcquire(t, a, task, "re-acquired by the peer")
	mustRelease(t, l2)
}

func testLockConcurrent(t *testing.T, a, b opsched.Store) {
	const workers, rounds = 8, 5
	task := name(t, "prune-sessions")
	for round := range rounds {
		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			got   = make(chan opsched.Lock, workers)
			errs  = make(chan error, workers)
		)
		for i := range workers {
			s := a
			if i%2 == 1 {
				s = b
			}
			wg.Go(func() {
				<-start
				l, ok, err := s.AcquireLock(t.Context(), task)
				switch {
				case err != nil:
					errs <- err
				case ok:
					got <- l
				}
			})
		}
		close(start)
		wg.Wait()
		close(got)
		close(errs)
		for err := range errs {
			t.Errorf("round %d: AcquireLock: %v", round, err)
		}
		var held []opsched.Lock
		for l := range got {
			held = append(held, l)
		}
		if len(held) != 1 {
			t.Errorf("round %d: %d of %d concurrent attempts acquired the lock, want exactly 1", round, len(held), workers)
		}
		for _, l := range held {
			mustRelease(t, l)
		}
	}
}

func testLockChurn(t *testing.T, a, b opsched.Store) {
	const workers, attempts = 6, 25
	task := name(t, "prune-sessions")
	var holders, maxHolders, acquired atomic.Int32
	var wg sync.WaitGroup
	for i := range workers {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Go(func() {
			for range attempts {
				l, ok, err := s.AcquireLock(t.Context(), task)
				if err != nil {
					t.Errorf("AcquireLock: %v", err)
					return
				}
				if !ok {
					continue
				}
				acquired.Add(1)
				n := holders.Add(1)
				for {
					m := maxHolders.Load()
					if n <= m || maxHolders.CompareAndSwap(m, n) {
						break
					}
				}
				holders.Add(-1)
				if err := l.Release(t.Context()); err != nil {
					t.Errorf("Release: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if m := maxHolders.Load(); m > 1 {
		t.Fatalf("%d holders had the lock at once", m)
	}
	if acquired.Load() == 0 {
		t.Fatal("no attempt ever acquired the lock")
	}
}

func testLockAcquireCtx(t *testing.T, a, b opsched.Store) {
	task := name(t, "prune-sessions")
	ctx, cancel := context.WithCancel(t.Context())
	l, ok, err := a.AcquireLock(ctx, task)
	if err != nil || !ok {
		cancel()
		t.Fatalf("AcquireLock: acquired=%v err=%v", ok, err)
	}
	// The scheduler acquires with the run's context, which shutdown cancels while the task may
	// still be running. The lock must stay held until Release.
	cancel()
	mustNotAcquire(t, b, task, "held, after the acquiring context was cancelled")

	// The scheduler releases on a context that ignores cancellation, with a deadline.
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer rcancel()
	if err := l.Release(rctx); err != nil {
		t.Fatalf("Release on a WithoutCancel context: %v", err)
	}
	mustRelease(t, mustAcquire(t, b, task))
}

func testLockDoubleRelease(t *testing.T, a, b opsched.Store) {
	task := name(t, "prune-sessions")
	first := mustAcquire(t, a, task)
	mustRelease(t, first)
	second := mustAcquire(t, b, task)
	if err := first.Release(t.Context()); err != nil {
		t.Logf("second Release returned %v (allowed)", err)
	}
	mustNotAcquire(t, a, task, "held by a new holder after the old holder released twice")
	mustRelease(t, second)
}

func testLockCrash(t *testing.T, a, b opsched.Store, crash func(*testing.T, opsched.Lock)) {
	task := name(t, "prune-sessions")
	l := mustAcquire(t, a, task)
	crash(t, l)
	deadline := time.Now().Add(10 * time.Second)
	for {
		l2, ok, err := b.AcquireLock(t.Context(), task)
		if err != nil {
			t.Fatalf("AcquireLock after crash: %v", err)
		}
		if ok {
			mustRelease(t, l2)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("lock still held 10s after its holder crashed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// base is the start time the run checks record: whole microseconds in UTC, which every
// database timestamp type holds exactly.
var base = time.Date(2026, 3, 14, 15, 9, 26, 535000000, time.UTC)

func listRuns(t *testing.T, s opsched.Store, task string, limit int) []opsched.TaskRun {
	t.Helper()
	runs, err := s.ListRuns(t.Context(), task, limit)
	if err != nil {
		t.Fatalf("ListRuns(%s, %d): %v", task, limit, err)
	}
	return runs
}

func startRun(t *testing.T, s opsched.Store, task string, at time.Time, meta map[string]any) int64 {
	t.Helper()
	id, err := s.StartRun(t.Context(), opsched.RunStart{Task: task, Host: "host-a", StartedAt: at, Metadata: meta})
	if err != nil {
		t.Fatalf("StartRun(%s): %v", task, err)
	}
	if id == 0 {
		t.Fatalf("StartRun(%s) returned id 0", task)
	}
	return id
}

// sameValue compares metadata values as text, since a store that encodes metadata as JSON
// reads numbers back as float64.
func sameValue(got, want any) bool { return fmt.Sprint(got) == fmt.Sprint(want) }

func testRunLifecycle(t *testing.T, a, b opsched.Store) {
	task := name(t, "prune-sessions")
	id := startRun(t, a, task, base, map[string]any{"interval_seconds": 60, "kept": "start"})

	runs := listRuns(t, b, task, 10)
	if len(runs) != 1 {
		t.Fatalf("after StartRun, peer lists %d runs, want 1", len(runs))
	}
	r := runs[0]
	if r.ID != id || r.Task != task || r.Status != opsched.StatusRunning || r.Host != "host-a" {
		t.Fatalf("running run = %+v, want id %d, task %s, status running, host host-a", r, id, task)
	}
	if !r.StartedAt.Equal(base) {
		t.Fatalf("StartedAt = %v, want %v", r.StartedAt, base)
	}
	if !r.FinishedAt.IsZero() {
		t.Fatalf("a running run has FinishedAt %v, want zero", r.FinishedAt)
	}
	if !sameValue(r.Metadata["interval_seconds"], 60) || r.Metadata["kept"] != "start" {
		t.Fatalf("start metadata = %v", r.Metadata)
	}

	end := base.Add(1500 * time.Millisecond)
	if err := b.FinishRun(t.Context(), id, opsched.RunFinish{
		Status:       opsched.StatusFailed,
		RowsAffected: 42,
		Error:        "upstream said no",
		Metadata:     map[string]any{"duration_ms": 1500, "kept": "finish"},
		FinishedAt:   end,
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	runs = listRuns(t, a, task, 10)
	if len(runs) != 1 {
		t.Fatalf("after FinishRun, %d runs, want 1", len(runs))
	}
	r = runs[0]
	if r.Status != opsched.StatusFailed || r.RowsAffected != 42 || r.Error != "upstream said no" {
		t.Fatalf("finished run = %+v", r)
	}
	if !r.FinishedAt.Equal(end) || !r.StartedAt.Equal(base) {
		t.Fatalf("times = %v to %v, want %v to %v", r.StartedAt, r.FinishedAt, base, end)
	}
	if !sameValue(r.Metadata["interval_seconds"], 60) || !sameValue(r.Metadata["duration_ms"], 1500) ||
		r.Metadata["kept"] != "finish" {
		t.Fatalf("merged metadata = %v, want start keys kept and finish keys winning", r.Metadata)
	}

	if runs := listRuns(t, a, name(t, "never-ran"), 10); len(runs) != 0 {
		t.Fatalf("a task with no runs lists %d", len(runs))
	}
}

func testRunOrder(t *testing.T, a, b opsched.Store) {
	task, other := name(t, "prune-sessions"), name(t, "sync-prices")
	first := startRun(t, a, task, base, nil)
	startRun(t, a, other, base, nil)
	second := startRun(t, b, task, base, nil) // the same start time: order of StartRun decides
	third := startRun(t, a, task, base.Add(time.Minute), nil)
	if err := a.FinishRun(t.Context(), first, opsched.RunFinish{Status: opsched.StatusSuccess, FinishedAt: base.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	runs := listRuns(t, b, task, 10)
	var ids []int64
	for _, r := range runs {
		if r.Task != task {
			t.Fatalf("ListRuns(%s) returned a run of %s", task, r.Task)
		}
		ids = append(ids, r.ID)
	}
	if want := []int64{third, second, first}; fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Fatalf("ListRuns order = %v, want newest first %v", ids, want)
	}
	if runs := listRuns(t, a, task, 2); len(runs) != 2 || runs[0].ID != third || runs[1].ID != second {
		t.Fatalf("ListRuns limit 2 = %+v, want the two newest", runs)
	}
}

func testRunDefaultLimit(t *testing.T, a, _ opsched.Store) {
	task := name(t, "prune-sessions")
	var last int64
	for i := range opsched.DefaultListLimit + 1 {
		last = startRun(t, a, task, base.Add(time.Duration(i)*time.Second), nil)
	}
	for _, limit := range []int{0, -1} {
		runs := listRuns(t, a, task, limit)
		if len(runs) != opsched.DefaultListLimit {
			t.Fatalf("ListRuns limit %d returned %d runs, want %d", limit, len(runs), opsched.DefaultListLimit)
		}
		if runs[0].ID != last {
			t.Fatalf("ListRuns limit %d starts at id %d, want the newest %d", limit, runs[0].ID, last)
		}
	}
}

func testRunIDs(t *testing.T, a, b opsched.Store) {
	const workers, each = 6, 5
	task := name(t, "prune-sessions")
	ids := make(chan int64, workers*each)
	var wg sync.WaitGroup
	for i := range workers {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Go(func() {
			for range each {
				id, err := s.StartRun(t.Context(), opsched.RunStart{Task: task, Host: "host-a", StartedAt: base})
				if err != nil {
					t.Errorf("StartRun: %v", err)
					return
				}
				ids <- id
			}
		})
	}
	wg.Wait()
	close(ids)
	seen := map[int64]bool{}
	for id := range ids {
		if id == 0 || seen[id] {
			t.Fatalf("StartRun returned id %d twice or zero", id)
		}
		seen[id] = true
	}
	if runs := listRuns(t, a, task, workers*each+10); len(runs) != len(seen) {
		t.Fatalf("listed %d runs, started %d", len(runs), len(seen))
	}
}
