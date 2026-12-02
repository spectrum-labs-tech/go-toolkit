package opschedtest_test

import (
	"testing"
	"time"

	"github.com/spectrum-labs-tech/go-toolkit/pkg/opsched/opschedtest"
)

func TestClock(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		after     time.Duration
		advance   time.Duration
		stop      bool
		wantFired bool
	}{
		{"not yet due", time.Minute, 59 * time.Second, false, false},
		{"exactly due", time.Minute, time.Minute, false, true},
		{"overdue", time.Minute, time.Hour, false, true},
		{"stopped", time.Minute, time.Hour, true, false},
		{"non-positive fires at once", 0, 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := opschedtest.NewClock(start)
			timer := c.NewTimer(tt.after)
			if tt.stop && !timer.Stop() {
				t.Fatal("Stop of a pending timer returned false")
			}
			c.Advance(tt.advance)
			if !c.Now().Equal(start.Add(tt.advance)) {
				t.Fatalf("Now = %v, want %v", c.Now(), start.Add(tt.advance))
			}
			select {
			case <-timer.C():
				if !tt.wantFired {
					t.Fatal("timer fired")
				}
			default:
				if tt.wantFired {
					t.Fatal("timer did not fire")
				}
			}
		})
	}
}

func TestClock_WaitForTimers(t *testing.T) {
	t.Parallel()
	c := opschedtest.NewClock(time.Unix(0, 0))
	go func() {
		c.NewTimer(time.Second)
		c.NewTimer(time.Second)
	}()
	c.WaitForTimers(t, 2)
	if c.Pending() != 2 {
		t.Fatalf("Pending = %d, want 2", c.Pending())
	}
	c.Advance(time.Second)
	if c.Pending() != 0 {
		t.Fatalf("Pending after firing = %d, want 0", c.Pending())
	}
}
