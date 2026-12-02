// Package opsched runs periodic operational tasks: one process runs a set of named tasks, each
// on its own interval, with a per-task timeout, optional UTC-hour and weekday windows, a
// runtime disable switch, durable run history and a lock that keeps a task to one replica at a
// time.
//
// The engine is standard library only and knows nothing about databases. Everything durable
// goes through a [Store] that the application supplies: [MemoryStore] covers a single process
// and tests, and an application that runs several replicas implements Store over its own
// database, with its own tables and migrations. The subpackage opschedtest holds a conformance
// suite that any Store runs against, and a fake [Clock] for tests. STORE.md, next to this file,
// describes the Store contract in prose and sketches a Postgres implementation.
//
// # Lifecycle of one run
//
// Every time a task is due, the scheduler:
//
//  1. skips it if it is outside its window (AllowedUTCHours, AllowedWeekday);
//  2. asks the store whether it is disabled, and skips it if so;
//  3. tries the store's lock, and skips it if another replica holds it;
//  4. records the start of a run, calls the task with its timeout, and records the result.
//
// A store error at any of steps 2 to 4 skips the run; a task never runs without its lock. The
// lock is released, and the result recorded, on a context that ignores cancellation (bounded by
// a few seconds), so both happen even while the scheduler shuts down. A panic in a task is
// recovered and recorded as a failed run.
//
// # Timing
//
// Each task has its own goroutine, so a slow or stuck task never delays another. The interval
// counts from the end of a run: runs of one task never overlap, and a run that takes longer
// than its interval is followed by one more run an interval later, never by a burst of missed
// ones. A task outside its window waits until the window next opens. Unless SkipRunOnStart is
// set, every task runs once as soon as [Scheduler.Run] starts. After a store error the task
// tries again after [Options].RetryDelay (or its interval, if that is shorter) instead of a full
// interval.
//
// Cancelling the context passed to [Scheduler.Run] cancels the tasks that are running and
// waits up to [Options].ShutdownTimeout for them to return.
//
// # Observability
//
// [Hooks] are optional callbacks for a run starting, finishing and being skipped, so an
// application can feed its own metrics without the engine importing a metrics library. Every
// value they carry is bounded (task names, statuses, skip reasons) except [Outcome].Err, which
// is for logs and alerts, not for metric labels. The scheduler also logs through log/slog.
package opsched
