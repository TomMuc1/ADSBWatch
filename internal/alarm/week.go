package alarm

import (
	"fmt"
	"strings"
	"time"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// The weekly summary is due on Monday from this hour (local time).
const weekHour = 8

// WeekSource is what the weekly summary reads from the database (*store.Writer).
type WeekSource interface {
	HasAlarm(rule string, since time.Time) (bool, error)
	Figures(from, to time.Time) (store.Figures, error)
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
	from := monday.AddDate(0, 0, -7)
	f, err := src.Figures(from, monday)
	if err != nil {
		return err
	}
	e.weekDone = monday
	subject, body := e.weekMail(cfg, f, from, monday.AddDate(0, 0, -1))
	// Like the system alarms: no aircraft, and not counted against the hourly limit.
	e.system(Entry{Time: now, Rule: RuleSummary, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg, subject, body)
	return nil
}

func (e *Engine) weekMail(cfg config.Config, f store.Figures, first, last time.Time) (subject, body string) {
	lang := cfg.Language
	date := i18n.T(lang, "fmt.date")
	period := first.Format(date) + " – " + last.Format(date)
	var b strings.Builder
	b.WriteString(i18n.T(lang, "mail.week.period", "period", period) + "\n\n")
	line := func(key string, v string) { fmt.Fprintf(&b, "%s: %s\n", i18n.T(lang, key), v) }
	line("stats.fig.passes", fmt.Sprint(f.Passes))
	line("stats.fig.aircraft", fmt.Sprint(f.Aircraft))
	line("stats.fig.missions", fmt.Sprintf("%d (%s %d, %s %d)", f.Mil+f.Gov,
		i18n.T(lang, "mission.mil"), f.Mil, i18n.T(lang, "mission.gov"), f.Gov))
	line("stats.fig.alarms", fmt.Sprint(f.Alarms))
	if e.BaseURL != nil {
		if base := e.BaseURL(); base != "" {
			b.WriteString("\n" + i18n.T(lang, "mail.week.link", "url", strings.TrimRight(base, "/")+"/stats.html") + "\n")
		}
	}
	return i18n.T(lang, "mail.week.subject", "period", period), b.String()
}
