# Writing a store for your database

`opsched` keeps everything durable behind the `Store` interface. `MemoryStore` is enough for one
process. When several replicas run the same tasks, they need a store over a database they all
share, so the lock and the disable switch mean the same thing everywhere.

**The toolkit ships no SQL and no migrations.** The schema and code below are a reference to
adapt, not something to import. Your application owns its tables, names them as it likes, creates
them in its own migrations and implements `Store` in its own code.

## The contract

Run `opschedtest.RunStoreConformance` against your store; it checks every point below.

**Disable switch.** `IsDisabled` says whether a task is switched off and why. A task the store has
never seen is enabled. `SetDisabled(task, true, reason)` switches it off, `SetDisabled(task, false,
"")` back on, and a second disable replaces the reason. The scheduler reads the switch before every
run, so do not cache it: a change made through any replica must be seen by the next read on every
other one. The scheduler never calls `SetDisabled`; your operator tooling does.

**Lock.** `AcquireLock` never waits. If another holder has the task's lock it returns
`(nil, false, nil)`; an error means the store could not tell, and the scheduler skips the run.
While a lock is held, no other caller, through the same store value or another replica's, may
acquire it, including when many try at the same moment. Locks of different tasks are independent.
The lock stays held until `Release`, even after the context passed to `AcquireLock` is cancelled
(the scheduler acquires with the run's context, which shutdown cancels while the task may still be
running). The scheduler calls `Release` once, on a context that ignores cancellation and has a
five-second deadline; a second call must be harmless and must never free a lock someone else has
acquired since. If the holder's process dies without releasing, the lock must become free on its
own: this is why a lock tied to a database session is better than a row with an "owner" column,
which a crash leaves behind.

**Runs.** `StartRun` inserts a run with status `running` and returns a unique, non-zero id.
`FinishRun` sets the status, count, error text and finish time, and merges its metadata into the
metadata `StartRun` recorded, the finishing keys winning. Times come from the scheduler's clock in
UTC: store them as given rather than with the database's `now()`. `ListRuns` returns a task's runs
newest first, in the order `StartRun` was called (two runs can have the same start time, so order
by the id, not the time), at most `limit` of them, and `DefaultListLimit` (100) for a non-positive
limit. Metadata is a small JSON object; reading numbers back as `float64` is fine.

**Concurrency and errors.** Every method may be called from many goroutines at once. Return errors
rather than panicking. A store error never makes the scheduler run a task without its lock: it
skips the run and tries again after `Options.RetryDelay`.

**Retention.** Run history grows by one row per run. Prune it in your own retention job; the
scheduler never deletes.

## Reference schema (PostgreSQL)

```sql
-- One row per run: inserted at start, updated at finish.
CREATE TABLE opsched_runs (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task          TEXT        NOT NULL,
    status        TEXT        NOT NULL,           -- running | success | failed
    host          TEXT        NOT NULL,
    rows_affected BIGINT      NOT NULL DEFAULT 0,
    error         TEXT        NOT NULL DEFAULT '',
    metadata      JSONB       NOT NULL DEFAULT '{}',
    started_at    TIMESTAMPTZ NOT NULL,
    finished_at   TIMESTAMPTZ                     -- NULL while running
);
CREATE INDEX opsched_runs_task_id ON opsched_runs (task, id DESC);

-- The disable switch. No row means enabled.
CREATE TABLE opsched_control (
    task       TEXT        PRIMARY KEY,
    disabled   BOOLEAN     NOT NULL,
    reason     TEXT        NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL
);
```

The lock needs no table: a session-level advisory lock, held on a connection set aside for the
run, is released by `pg_advisory_unlock` or, if the process dies, when the session ends.

## Sketch of a Postgres store

`database/sql` only; error wrapping and the metadata codec are trimmed. `IsDisabled`,
`SetDisabled` and `ListRuns` are plain queries on the tables above and are left out.

```go
type Store struct {
	db  *sql.DB
	now func() time.Time // for opsched_control.updated_at
}

// lockKey maps a task to an advisory lock key. The prefix keeps these keys apart from any
// other advisory locks the application takes in the same database.
func lockKey(task string) int64 {
	h := fnv.New64a()
	h.Write([]byte("opsched:" + task))
	return int64(h.Sum64())
}

func (s *Store) AcquireLock(ctx context.Context, task string) (opsched.Lock, bool, error) {
	conn, err := s.db.Conn(ctx) // a dedicated connection: the lock lives on its session
	if err != nil {
		return nil, false, err
	}
	key := lockKey(task)
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil || !ok {
		discard(conn) // never return a connection to the pool in an unknown lock state
		return nil, false, err
	}
	return &pgLock{conn: conn, key: key}, true, nil
}

type pgLock struct {
	mu   sync.Mutex
	conn *sql.Conn // nil once released
	key  int64
}

func (l *pgLock) Release(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return nil // already released: a second call frees nothing
	}
	conn := l.conn
	l.conn = nil
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, l.key); err != nil {
		// The unlock may not have happened. Returning this connection to the pool would keep
		// the lock held by an idle session; closing it ends the session and frees the lock.
		discard(conn)
		return err
	}
	return conn.Close() // back to the pool, unlocked
}

// discard closes conn and removes it from the pool, ending its session.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (s *Store) StartRun(ctx context.Context, r opsched.RunStart) (int64, error) {
	meta, _ := json.Marshal(orEmpty(r.Metadata))
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO opsched_runs (task, status, host, metadata, started_at)
		 VALUES ($1, 'running', $2, $3, $4) RETURNING id`,
		r.Task, r.Host, meta, r.StartedAt).Scan(&id)
	return id, err
}

func (s *Store) FinishRun(ctx context.Context, id int64, f opsched.RunFinish) error {
	meta, _ := json.Marshal(orEmpty(f.Metadata))
	_, err := s.db.ExecContext(ctx,
		`UPDATE opsched_runs
		 SET status = $2, rows_affected = $3, error = $4,
		     metadata = metadata || $5::jsonb, finished_at = $6
		 WHERE id = $1`,
		id, f.Status, f.RowsAffected, f.Error, meta, f.FinishedAt)
	return err
}
```

Things to keep in mind with Postgres:

- **Connection pool size.** Every running task holds one connection for its whole run, on top of
  what the task itself uses. Size the pool for the number of tasks that can run at once.
- **Poolers.** Session advisory locks need a real session. Through a pooler in transaction mode
  (PgBouncer's default) the lock is taken on a server connection the next statement may not get.
  Connect the store directly, or through a session-mode pool.
- **Roles.** The role the scheduler connects as needs `SELECT, INSERT, UPDATE` on the runs table,
  `SELECT` on the control table, and the execute rights on the advisory lock functions that every
  role has by default. Operator tooling that disables tasks needs `INSERT, UPDATE` on the control
  table.

## Testing it

Point the conformance suite at a test database. It uses random task names and leaves its rows
behind, so it runs safely on a shared database alongside other tests.

```go
func TestStore_Conformance(t *testing.T) {
	opschedtest.RunStoreConformance(t, opschedtest.Config{
		NewStore: func(t *testing.T) opsched.Store { return NewStore(openTestDB(t)) },
		// Another replica: a separate pool on the same database.
		Peer: func(t *testing.T, _ opsched.Store) opsched.Store { return NewStore(openTestDB(t)) },
		// A crash: the holder's session ends without unlocking.
		Crash: func(t *testing.T, l opsched.Lock) {
			pl := l.(*pgLock)
			discard(pl.conn)
		},
	})
}
```
