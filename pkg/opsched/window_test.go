package opsched

import (
	"testing"
	"time"
)

// base is a Tuesday, 10:00 UTC.
var base = time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

func hours(start, end int) *UTCHourWindow { return &UTCHourWindow{Start: start, End: end} }

func weekday(d time.Weekday) *time.Weekday { return &d }

func TestNextWaitFrom(t *testing.T) {
	t.Parallel()
	const hour, week = time.Hour, 7 * 24 * time.Hour
	inTwoDays := (base.Weekday() + 2) % 7
	tests := []struct {
		name string
		task Task
		now  time.Time
		want time.Duration
	}{
		{"no window: the interval", Task{Interval: hour}, base, hour},
		{"inside an hour window: the interval", Task{Interval: hour, AllowedUTCHours: hours(8, 12)}, base, hour},
		{"before today's window: until it opens", Task{Interval: hour, AllowedUTCHours: hours(12, 14)}, base, 2 * hour},
		{"past today's window: until tomorrow's", Task{Interval: hour, AllowedUTCHours: hours(2, 6)}, base, 16 * hour},
		{"window ending at midnight, inside", Task{Interval: hour, AllowedUTCHours: hours(20, 24)}, base.Add(11 * hour), hour},
		{"weekday in two days: its midnight", Task{Interval: week, AllowedWeekday: weekday(inTwoDays)}, base, 38 * hour},
		{"weekday today, no hours: the interval", Task{Interval: week, AllowedWeekday: weekday(base.Weekday())}, base, week},
		{"weekday today, inside hours: the interval", Task{Interval: week, AllowedWeekday: weekday(base.Weekday()), AllowedUTCHours: hours(8, 12)}, base, week},
		{"weekday today, before hours: until they open", Task{Interval: week, AllowedWeekday: weekday(base.Weekday()), AllowedUTCHours: hours(12, 14)}, base, 2 * hour},
		{"weekday today, past hours: next week", Task{Interval: week, AllowedWeekday: weekday(base.Weekday()), AllowedUTCHours: hours(2, 3)}, base, week - 8*hour},
		{"a non-UTC now is read in UTC", Task{Interval: hour, AllowedUTCHours: hours(12, 14)}, base.In(time.FixedZone("UTC+5", 5*3600)), 2 * hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := nextWaitFrom(tt.task, tt.now); got != tt.want {
				t.Errorf("nextWaitFrom = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInWindow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		task Task
		want bool
	}{
		{"no window", Task{}, true},
		{"inside hours", Task{AllowedUTCHours: hours(10, 11)}, true},
		{"end is exclusive", Task{AllowedUTCHours: hours(9, 10)}, false},
		{"right weekday", Task{AllowedWeekday: weekday(time.Tuesday)}, true},
		{"wrong weekday", Task{AllowedWeekday: weekday(time.Sunday)}, false},
		{"right weekday, wrong hour", Task{AllowedWeekday: weekday(time.Tuesday), AllowedUTCHours: hours(2, 3)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := inWindow(tt.task, base); got != tt.want {
				t.Errorf("inWindow = %v, want %v", got, tt.want)
			}
		})
	}
}

// simulateRuns drives a task on a virtual clock for days, each run taking runFor, and counts
// the runs started on each UTC date, applying the same gate and wait the scheduler does.
func simulateRuns(task Task, from time.Time, days int, runFor time.Duration) map[string]int {
	runs := map[string]int{}
	for now, end := from, from.AddDate(0, 0, days); now.Before(end); {
		if inWindow(task, now) {
			runs[now.Format(time.DateOnly)]++
			now = now.Add(runFor)
		}
		now = now.Add(nextWaitFrom(task, now))
	}
	return runs
}

// A daily or weekly task in a one-hour window runs exactly once per window, starting outside it.
// Each run starts a little later than the last (the interval counts from the end of a run), and
// the run that finally ends past the window resets the wait to the window's opening, so the
// drift never skips a day.
func TestWindowedTask_RunsOncePerWindow(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 10, 17, 11, 0, 0, 0, time.UTC) // a process start outside the window
	const days = 84                                         // long enough for the drift to reach the window's end several times

	daily := Task{Interval: 24 * time.Hour, AllowedUTCHours: hours(2, 3)}
	runs := simulateRuns(daily, start, days, 7*time.Minute)
	if len(runs) != days {
		t.Errorf("daily window: runs on %d of %d days", len(runs), days)
	}
	for d, n := range runs {
		if n != 1 {
			t.Errorf("daily window: %d runs on %s, want 1", n, d)
		}
	}

	weekly := Task{Interval: 7 * 24 * time.Hour, AllowedUTCHours: hours(4, 5), AllowedWeekday: weekday(time.Sunday)}
	runs = simulateRuns(weekly, start, days, 7*time.Minute)
	if len(runs) != days/7 {
		t.Errorf("weekly window: runs on %d days, want %d", len(runs), days/7)
	}
	for d, n := range runs {
		day, _ := time.Parse(time.DateOnly, d)
		if n != 1 || day.Weekday() != time.Sunday {
			t.Errorf("weekly window: %d runs on %s (%s), want 1 on Sundays only", n, d, day.Weekday())
		}
	}
}
