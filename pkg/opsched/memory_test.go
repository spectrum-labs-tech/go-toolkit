package opsched_test

import (
	"testing"
	"time"

	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched"
	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched/opschedtest"
)

func TestMemoryStore_Conformance(t *testing.T) {
	t.Parallel()
	opschedtest.RunStoreConformance(t, opschedtest.Config{
		NewStore: func(*testing.T) opsched.Store { return opsched.NewMemoryStore() },
	})
}

func TestMemoryStore_KeepsTheNewestRuns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		keep     int
		started  int
		wantKept int
	}{
		{"under the cap keeps all", 5, 3, 3},
		{"at the cap keeps all", 5, 5, 5},
		{"over the cap drops the oldest", 5, 8, 5},
		{"non-positive keep uses the default", 0, 3, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := opsched.NewMemoryStoreSize(tt.keep)
			var ids []int64
			for range tt.started {
				id, err := s.StartRun(t.Context(), opsched.RunStart{Task: "prune-sessions", StartedAt: time.Unix(0, 0)})
				if err != nil {
					t.Fatalf("StartRun: %v", err)
				}
				ids = append(ids, id)
			}
			runs, _ := s.ListRuns(t.Context(), "prune-sessions", 100)
			if len(runs) != tt.wantKept {
				t.Fatalf("kept %d runs, want %d", len(runs), tt.wantKept)
			}
			if runs[len(runs)-1].ID != ids[tt.started-tt.wantKept] {
				t.Fatalf("oldest kept id %d, want %d", runs[len(runs)-1].ID, ids[tt.started-tt.wantKept])
			}
			// Finishing a dropped run is a no-op, not an error.
			if err := s.FinishRun(t.Context(), ids[0], opsched.RunFinish{Status: opsched.StatusSuccess}); err != nil {
				t.Fatalf("FinishRun of a dropped run: %v", err)
			}
		})
	}
}

func TestMemoryStore_ListRunsReturnsCopies(t *testing.T) {
	t.Parallel()
	s := opsched.NewMemoryStore()
	meta := map[string]any{"k": "v"}
	if _, err := s.StartRun(t.Context(), opsched.RunStart{Task: "sync-prices", Metadata: meta}); err != nil {
		t.Fatal(err)
	}
	meta["k"] = "changed by the caller"
	runs, _ := s.ListRuns(t.Context(), "sync-prices", 1)
	runs[0].Metadata["k"] = "changed by a reader"
	again, _ := s.ListRuns(t.Context(), "sync-prices", 1)
	if again[0].Metadata["k"] != "v" {
		t.Fatalf("stored metadata = %v, want it untouched by callers", again[0].Metadata)
	}
}
