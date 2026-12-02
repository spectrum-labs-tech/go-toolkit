# go-toolkit

Reusable Go packages for building secure web services.

## Packages

| Package | Description |
|---|---|
| [`pkg/env`](pkg/env) | Typed environment variable helpers with fallback values |
| [`pkg/jwt`](pkg/jwt) | JWT manager for access tokens, refresh tokens, and OAuth exchange codes |
| [`pkg/ginmiddleware`](pkg/ginmiddleware) | Gin middleware for auth, CSRF, cookies, caching, and rate limiting |
| [`pkg/notify`](pkg/notify) | Operational notifications to a chat channel (Discord webhooks), with no secret in errors |
| [`pkg/opsched`](pkg/opsched) | Scheduler for periodic operational tasks over a pluggable store: per-task interval, timeout, lock, disable switch and run history |

## opsched

`pkg/opsched` runs named periodic tasks (pruning, syncing, reports), each on its own interval and
timeout, so a slow task never delays another. Before each run it checks a runtime disable switch
and takes a per-task lock, so with several replicas a task runs on one at a time; it records every
run, recovers panics as failures, and on shutdown waits a bounded time for running tasks.

The engine is standard library only and talks to storage through the `Store` interface.
`MemoryStore` covers a single process and tests; for replicas, implement `Store` over your own
database, with your own tables and migrations, and check it with
`opschedtest.RunStoreConformance`. The toolkit ships no SQL:
[`pkg/opsched/STORE.md`](pkg/opsched/STORE.md) states the contract and sketches a Postgres store.

```go
sched, err := opsched.New(store, []opsched.Task{{
	Name:     "prune-sessions",
	Interval: time.Hour,
	Timeout:  5 * time.Minute,
	Run: func(ctx context.Context, log *slog.Logger) (opsched.TaskResult, error) {
		n, err := sessions.PruneExpired(ctx)
		return opsched.TaskResult{RowsAffected: n}, err
	},
}}, opsched.Options{Logger: logger})
if err != nil {
	return err
}
return sched.Run(ctx) // until ctx is cancelled
```

Metrics stay outside the engine: `Options.Hooks` reports each start, finish (status, duration,
count) and skip (`disabled`, `locked`, `outside_window`, `store_error`).

## Install

```
go get github.com/spectrum-labs-tech/go-toolkit
```

## Testing

```
task test
```
