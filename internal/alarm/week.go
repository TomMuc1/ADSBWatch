package alarm

import (
	"log"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/clock"
)

// The weekly summary is due on Monday from this hour (local time).
const weekHour = 8

// WeekSource is what the weekly summary reads from the database (*store.Writer).
type WeekSource interface {
	ReportSource
	HasAlarm(rule string, since time.Time) (bool, error)
}

// weekPause is the time until a summary that could not be sent is tried again.
const weekPause = 3 * time.Hour

// WeekTick sends the summary of the previous week (Monday to Sunday) once it is due, once a week; a missed
// Monday is caught up the same week, also if it could not be sent.
// Call about once per minute, always from the same goroutine. With an error (database not
// reachable) nothing happens and the next call tries again.
func (e *Engine) WeekTick(src WeekSource, q WeekQuery, now time.Time) error {
	cfg := e.Store.Get()
	if !cfg.Mail.Weekly {
		return nil
	}
	loc := cfg.Location()
	today := now.In(loc)
	y, m, d := today.Date()
	d -= (int(today.Weekday()) + 6) % 7 // back to Monday
	monday := clock.DayStart(y, m, d, loc)
	e.weekMu.Lock()
	idle := !monday.Equal(e.weekDone) && !now.Before(e.weekAgain)
	e.weekMu.Unlock()
	if now.Before(time.Date(y, m, d, weekHour, 0, 0, 0, loc)) || !idle {
		return nil
	}
	week, known := monday.Format("2006-01-02"), ""
	if e.Backup != nil {
		known = e.Backup.Load().WeekDone
	}
	sent := known == week
	if known == "" { // sent by a version that did not keep it
		var err error
		if sent, err = src.HasAlarm(RuleSummary, monday); err != nil {
			return err
		}
	}
	if sent {
		e.setWeek(monday, time.Time{})
		return nil
	}
	r, err := BuildWeekReport(src, q, clock.DayStart(y, m, d-7, loc))
	if err != nil {
		return err
	}
	r.Backup = backupWeek(e.Backup, now)
	e.setWeek(monday, time.Time{}) // also while it is on its way
	// Like the system alarms: no aircraft, and not counted against the hourly limit.
	e.systemThen(Entry{Time: now, Rule: RuleSummary, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg,
		e.weekMessage(cfg.Language, cfg.Units, r), func(done bool) {
			if !done {
				e.setWeek(time.Time{}, now.Add(weekPause))
				return
			}
			if e.Backup == nil {
				return
			}
			if err := e.Backup.Update(func(s *backup.State) { s.WeekDone = week }); err != nil {
				log.Printf("weekly summary: %v", err)
			}
		})
	return nil
}

// setWeek notes the Monday of the week that is done, and when to try again if none is.
func (e *Engine) setWeek(done, again time.Time) {
	e.weekMu.Lock()
	e.weekDone, e.weekAgain = done, again
	e.weekMu.Unlock()
}
