package alarm

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// SpaceTick warns once when the free space for the databases runs short (SPEC 8): a system event and, with
// system alarms, a mail; again only after there was enough in between. With still less space it notes the size of
// the overflight database (used), which the nightly run then keeps. The state is in st, so that a
// restart does not repeat it. Call about once per minute.
func (e *Engine) SpaceTick(d store.DiskInfo, used func() (int64, error), st *backup.StateFile, now time.Time) {
	if d.Error != "" || d.TotalBytes == 0 {
		return // unknown
	}
	s, cfg := st.Load(), e.Store.Get()
	low := d.Low(s.LowSpace)
	due, mailed, listed := warnState(cfg, low, s.SpaceMailed, s.SpaceListed)
	keep, deleted := s.KeepSize, s.DeletedBefore // of this moment; the maintenance and the checks may change them meanwhile
	if !d.Replacing(keep > 0) {
		keep = 0
	} else if keep == 0 {
		if n, err := used(); err == nil && n > 0 { // else in a minute
			keep = n
		}
	}
	args := []interface{}{"free", d.FreeBytes >> 20, "need", d.NeedBytes >> 20}
	if e.Event != nil {
		if low && !s.LowSpace {
			e.Event(now, "warn", i18n.PackKey("event.space_low", args...))
		}
		if keep > 0 && s.KeepSize == 0 {
			e.Event(now, "warn", i18n.PackKey("event.space_replacing", "free", d.FreeBytes>>20))
		}
		if !low && s.LowSpace {
			e.Event(now, "info", i18n.PackKey("event.space_ok", args...))
		}
	}
	if due {
		lang := cfg.Language
		body := i18n.T(lang, "mail.space_low.body", args...) + "\n\n"
		if deleted != "" {
			body += i18n.T(lang, "hint.space.deleted", "date", localDay(lang, deleted)) + "\n"
		}
		body += i18n.T(lang, "hint.space.why", "limit", strings.Replace(strconv.FormatFloat(float64(d.ReplaceBytes)/(1<<30), 'f', 1, 64), ".", i18n.T(lang, "fmt.decimal"), 1)) + "\n"
		e.warn(cfg, now, "mail.space_low.subject", body)
	}
	if err := st.Update(func(now *backup.State) {
		now.LowSpace, now.SpaceMailed, now.SpaceListed = low, mailed, listed
		if now.KeepSize == s.KeepSize {
			now.KeepSize = keep
		}
		if !low {
			now.DeletedBefore = ""
		}
	}); err != nil {
		log.Printf("backup state: %v", err)
	}
}

// warnState says whether the warning about something that lasts (on) is due now, and what to remember: whether its
// mail is out and whether it is in the alert log. While no mail can go out it is only listed, once; the mail
// follows as soon as mails are on and there is a recipient.
func warnState(cfg config.Config, on, mailed, listed bool) (due, nowMailed, nowListed bool) {
	if !on || !cfg.Alarm.SystemAlarms {
		return false, false, false
	}
	can := cfg.Mail.Send && len(cfg.Mail.Recipients) > 0
	return !mailed && (can || !listed), mailed || can, true
}

// localDay formats a day given as 2006-01-02 for people.
func localDay(lang, day string) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return day
	}
	return t.Format(i18n.T(lang, "fmt.date"))
}

// CheckedFile is a database that is checked for damage.
type CheckedFile struct {
	Kind backup.Kind // KindOverflights or KindMetrics
	Path string
}

// CheckFiles looks for damage in the databases once a month (SPEC 8) and notes the result in st, new damage also
// as a system event; DamageTick sends the mail. A file that could not be checked is tried again in the
// next night. It can take many minutes and ends when ctx does.
func (e *Engine) CheckFiles(ctx context.Context, files []CheckedFile, st *backup.StateFile, now time.Time) {
	if !st.Load().CheckDue(now) {
		return
	}
	all := true
	for _, f := range files {
		before, err := os.Stat(f.Path)
		damage := ""
		if err == nil {
			damage, err = store.CheckFile(ctx, f.Path)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("check of %s: %v (tried again next night)", filepath.Base(f.Path), err)
			all = false
			continue
		}
		if after, err := os.Stat(f.Path); err != nil || !os.SameFile(before, after) {
			all = false // replaced meanwhile: the result is that of the previous file
			continue
		}
		found := false
		if err := st.Update(func(s *backup.State) { found = s.SetDamage(f.Kind, damage) }); err != nil {
			log.Printf("backup state: %v", err)
		}
		if damage == "" {
			log.Printf("check of %s: no damage", filepath.Base(f.Path))
		} else if found && e.Event != nil {
			e.Event(time.Now(), "error", i18n.PackKey("event.db_damaged", "name", filepath.Base(f.Path), "error", damage))
		}
	}
	if all {
		if err := st.Update(func(s *backup.State) { s.Checked = now.UnixMilli() }); err != nil {
			log.Printf("backup state: %v", err)
		}
	}
}

// DamageTick sends one mail, with system alarms, while there is a damaged database. Call about once per minute.
func (e *Engine) DamageTick(files []CheckedFile, st *backup.StateFile, now time.Time) {
	s, cfg := st.Load(), e.Store.Get()
	due, mailed, listed := warnState(cfg, s.Damage.Any(), s.DamageMailed, s.DamageListed)
	if due {
		lang, body := cfg.Language, ""
		for _, f := range files {
			if f.Kind == backup.KindOverflights && s.Damage.Overflights != "" || f.Kind == backup.KindMetrics && s.Damage.Metrics != "" {
				body += i18n.T(lang, "hint.damage.title", "name", filepath.Base(f.Path)) + ".\n"
			}
		}
		e.warn(cfg, now, "mail.damage.subject", body+"\n"+i18n.T(lang, "hint.damage.what")+"\n"+i18n.T(lang, "hint.damage.until")+"\n")
	}
	if err := st.Update(func(now *backup.State) {
		if now.Damage == s.Damage { // else there is news, which gets a mail of its own
			now.DamageMailed, now.DamageListed = mailed, listed
		}
	}); err != nil {
		log.Printf("backup state: %v", err)
	}
}

// warn sends a system mail with the address of the pages.
func (e *Engine) warn(cfg config.Config, now time.Time, subject, body string) {
	if e.BaseURL != nil {
		if base := e.BaseURL(); base != "" {
			body += "\n" + base + "/settings.html\n"
		}
	}
	e.systemText(Entry{Time: now, Rule: RuleSystem, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg, i18n.T(cfg.Language, subject), body)
}
