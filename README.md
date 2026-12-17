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
| [`pkg/smtpmail`](pkg/smtpmail) | SMTP sender for an app's own transactional mail: TLS always verified, permanent vs temporary errors, no secret or recipient in errors |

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

## smtpmail

`pkg/smtpmail` sends an app's own transactional mail (sign-in links, notices) through an SMTP relay,
standard library only. It carries transport and no message text. STARTTLS is the default and is
required: a server that does not offer it is an error, never a plaintext fallback. The certificate
is verified against the host name (TLS 1.2 or later), and credentials go only over TLS or to a
loopback host. `IsPermanent(err)` tells a 5xx reply or an invalid message from a temporary failure;
apps take the `Sender` interface so tests can pass a fake.

```go
c, err := smtpmail.New(smtpmail.Config{
	Host: "smtp.example.test", Username: user, Password: pass,
	From: "Example <noreply@example.test>",
})
if err != nil {
	return err
}
err = c.Send(ctx, smtpmail.Message{To: addr, Subject: "Your sign-in link", Text: body})
if smtpmail.IsPermanent(err) {
	// do not retry
}
```

## Install

```
go get github.com/spectrum-labs-tech/go-toolkit
```

## Testing

```
task test
```
