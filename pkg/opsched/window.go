package opsched

import "time"

// inWindow reports whether now falls inside the task's weekday and UTC-hour windows. A task
// with neither is always inside.
func inWindow(task Task, now time.Time) bool {
	now = now.UTC()
	if wd := task.AllowedWeekday; wd != nil && now.Weekday() != *wd {
		return false
	}
	if w := task.AllowedUTCHours; w != nil {
		if h := now.Hour(); h < w.Start || h >= w.End {
			return false
		}
	}
	return true
}

// nextWaitFrom is how long a task waits, from now, before it is next due. A task outside its
// window waits until the window next opens rather than a full interval, so it neither drifts
// out of its window for good nor misses a day: a run that ends past the window's close resets
// the wait to the next opening.
func nextWaitFrom(task Task, now time.Time) time.Duration {
	now = now.UTC()
	startHour := 0
	if task.AllowedUTCHours != nil {
		startHour = task.AllowedUTCHours.Start
	}

	if wd := task.AllowedWeekday; wd != nil {
		daysUntil := (int(*wd) - int(now.Weekday()) + 7) % 7
		if daysUntil == 0 {
			if w := task.AllowedUTCHours; w != nil {
				if now.Hour() < w.Start {
					next := time.Date(now.Year(), now.Month(), now.Day(), w.Start, 0, 0, 0, time.UTC)
					return next.Sub(now)
				}
				if now.Hour() >= w.End {
					daysUntil = 7 // past today's window: the same weekday next week
				}
			}
		}
		if daysUntil > 0 {
			next := time.Date(now.Year(), now.Month(), now.Day()+daysUntil, startHour, 0, 0, 0, time.UTC)
			return next.Sub(now)
		}
		// Inside the window on the right weekday.
		return task.Interval
	}

	if w := task.AllowedUTCHours; w != nil {
		if now.Hour() < w.Start || now.Hour() >= w.End {
			next := time.Date(now.Year(), now.Month(), now.Day(), w.Start, 0, 0, 0, time.UTC)
			if !next.After(now) {
				next = next.AddDate(0, 0, 1)
			}
			return next.Sub(now)
		}
	}
	return task.Interval
}
