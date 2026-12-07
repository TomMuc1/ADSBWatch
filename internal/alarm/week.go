package alarm

import (
	"time"
)

// The weekly summary is due on Monday from this hour (local time).
const weekHour = 8

// WeekSource is what the weekly summary reads from the database (*store.Writer).
type WeekSource interface {
	ReportSource
	HasAlarm(rule string, since time.Time) (bool, error)
}

// WeekTick sends the summary of the previous week (Monday to Sunday) once it is due and the
// alarm log has none for the current week yet; a missed Monday is caught up the same week.
// Call about once per minute, always from the same goroutine. With an error (database not
// reachable) nothing happens and the next call tries again.
func (e *Engine) WeekTick(src WeekSource, now time.Time) error {
	cfg := e.Store.Get()
	if !cfg.Mail.Weekly {
		return nil
	}
	loc := cfg.Location()
	today := now.In(loc)
	y, m, d := today.Date()
	d -= (int(today.Weekday()) + 6) % 7 // back to Monday
	monday := time.Date(y, m, d, 0, 0, 0, 0, loc)
	// weekDone covers the time until the entry of a running delivery is in the log.
	if now.Before(time.Date(y, m, d, weekHour, 0, 0, 0, loc)) || monday.Equal(e.weekDone) {
		return nil
	}
	sent, err := src.HasAlarm(RuleSummary, monday)
	if err != nil {
		return err
	}
	if sent {
		e.weekDone = monday
		return nil
	}
	r, err := BuildWeekReport(src, time.Date(y, m, d-7, 0, 0, 0, 0, loc))
	if err != nil {
		return err
	}
	e.weekDone = monday
	// Like the system alarms: no aircraft, and not counted against the hourly limit.
	e.system(Entry{Time: now, Rule: RuleSummary, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg,
		e.weekMessage(cfg.Language, cfg.Units, r))
	return nil
}
