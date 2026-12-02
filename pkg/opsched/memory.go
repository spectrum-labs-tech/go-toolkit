package opsched

import (
	"context"
	"maps"
	"sync"
)

// DefaultMemoryRuns is how many runs per task a [MemoryStore] keeps by default.
const DefaultMemoryRuns = 1000

// MemoryStore is a [Store] held in memory, for a single process and for tests. Its locks are
// process-local, so it does not coordinate replicas: for those, implement Store over a shared
// database (see STORE.md). It keeps the most recent runs of each task (DefaultMemoryRuns unless
// set with [NewMemoryStoreSize]) and drops older ones, so a long-running process does not grow
// without bound. Safe for concurrent use.
type MemoryStore struct {
	mu       sync.Mutex
	disabled map[string]string // task -> reason; present means disabled
	locks    map[string]uint64 // task -> token of the current holder
	runs     map[string][]TaskRun
	runTask  map[int64]string // run id -> task, for FinishRun
	nextID   int64
	nextTok  uint64
	keep     int
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore returns an empty in-memory store that keeps DefaultMemoryRuns runs per task.
func NewMemoryStore() *MemoryStore { return NewMemoryStoreSize(DefaultMemoryRuns) }

// NewMemoryStoreSize returns an empty in-memory store that keeps the most recent keep runs per
// task. A non-positive keep uses DefaultMemoryRuns.
func NewMemoryStoreSize(keep int) *MemoryStore {
	if keep <= 0 {
		keep = DefaultMemoryRuns
	}
	return &MemoryStore{
		disabled: map[string]string{},
		locks:    map[string]uint64{},
		runs:     map[string][]TaskRun{},
		runTask:  map[int64]string{},
		keep:     keep,
	}
}

// IsDisabled implements Store.
func (m *MemoryStore) IsDisabled(_ context.Context, task string) (bool, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reason, ok := m.disabled[task]
	return ok, reason, nil
}

// SetDisabled implements Store.
func (m *MemoryStore) SetDisabled(_ context.Context, task string, disabled bool, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if disabled {
		m.disabled[task] = reason
	} else {
		delete(m.disabled, task)
	}
	return nil
}

// AcquireLock implements Store. It returns (nil, false, nil) when the lock is held.
func (m *MemoryStore) AcquireLock(_ context.Context, task string) (Lock, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, held := m.locks[task]; held {
		return nil, false, nil
	}
	m.nextTok++
	m.locks[task] = m.nextTok
	return &memLock{store: m, task: task, token: m.nextTok}, true, nil
}

// memLock is a MemoryStore lock. Its token makes a second Release harmless: it frees the lock
// only while this holder still has it.
type memLock struct {
	store *MemoryStore
	task  string
	token uint64
}

// Release implements Lock.
func (l *memLock) Release(context.Context) error {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if l.store.locks[l.task] == l.token {
		delete(l.store.locks, l.task)
	}
	return nil
}

// StartRun implements Store.
func (m *MemoryStore) StartRun(_ context.Context, r RunStart) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	runs := append(m.runs[r.Task], TaskRun{
		ID:        m.nextID,
		Task:      r.Task,
		Status:    StatusRunning,
		Host:      r.Host,
		Metadata:  maps.Clone(r.Metadata),
		StartedAt: r.StartedAt,
	})
	if drop := len(runs) - m.keep; drop > 0 {
		for _, old := range runs[:drop] {
			delete(m.runTask, old.ID)
		}
		runs = append([]TaskRun(nil), runs[drop:]...)
	}
	m.runs[r.Task] = runs
	m.runTask[m.nextID] = r.Task
	return m.nextID, nil
}

// FinishRun implements Store. Finishing a run the store no longer has (dropped as old, or
// never started) does nothing.
func (m *MemoryStore) FinishRun(_ context.Context, id int64, f RunFinish) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.runTask[id]
	if !ok {
		return nil
	}
	runs := m.runs[task]
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].ID != id {
			continue
		}
		r := &runs[i]
		r.Status = f.Status
		r.RowsAffected = f.RowsAffected
		r.Error = f.Error
		r.FinishedAt = f.FinishedAt
		if len(f.Metadata) > 0 {
			if r.Metadata == nil {
				r.Metadata = make(map[string]any, len(f.Metadata))
			}
			maps.Copy(r.Metadata, f.Metadata)
		}
		return nil
	}
	return nil
}

// ListRuns implements Store: newest first, at most limit (DefaultListLimit when non-positive).
// The returned runs are copies.
func (m *MemoryStore) ListRuns(_ context.Context, task string, limit int) ([]TaskRun, error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := m.runs[task]
	n := min(limit, len(runs))
	out := make([]TaskRun, 0, n)
	for i := len(runs) - 1; i >= len(runs)-n; i-- {
		r := runs[i]
		r.Metadata = maps.Clone(r.Metadata)
		out = append(out, r)
	}
	return out, nil
}
