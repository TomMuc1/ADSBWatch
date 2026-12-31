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
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/store"
)

// warnPause is the time until a warning that could not be sent is tried again.
const warnPause = 3 * time.Hour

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
	due, on := e.warnDue(cfg, "mail.space_low.subject", low, lasting{s.SpaceMailed, s.SpaceListed}, now)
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
		e.warn(cfg, now, "mail.space_low.subject", body, func() error {
			return st.Update(func(s *backup.State) { s.SpaceMailed = true })
		})
	}
	if err := st.Update(func(now *backup.State) {
		now.LowSpace, now.SpaceMailed, now.SpaceListed = low, now.SpaceMailed && on, on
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

// warning is the mail of a warning that is on its way (out), or when to try again after it could not be sent.
type warning struct {
	out   bool
	again time.Time
}

// warnDue says whether the warning about something that lasts is due now, and whether it is on: it lasts and system
// alarms are on. While no mail can go out it is only listed, once; the mail follows as soon as one can.
func (e *Engine) warnDue(cfg config.Config, subject string, lasts bool, known lasting, now time.Time) (due, on bool) {
	if !lasts || !cfg.Alarm.SystemAlarms {
		return false, false
	}
	e.warnMu.Lock()
	defer e.warnMu.Unlock()
	w := e.warns[subject]
	return known.due(canMail(cfg)) && !w.out && !now.Before(w.again), true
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
	due, on := e.warnDue(cfg, "mail.damage.subject", s.Damage.Any(), lasting{s.DamageMailed, s.DamageListed}, now)
	if due {
		lang, body := cfg.Language, ""
		for _, f := range files {
			if f.Kind == backup.KindOverflights && s.Damage.Overflights != "" || f.Kind == backup.KindMetrics && s.Damage.Metrics != "" {
				body += i18n.T(lang, "hint.damage.title", "name", filepath.Base(f.Path)) + ".\n"
			}
		}
		e.warn(cfg, now, "mail.damage.subject", body+"\n"+i18n.T(lang, "hint.damage.what")+"\n"+i18n.T(lang, "hint.damage.until")+"\n", func() error {
			return st.Update(func(now *backup.State) {
				if now.Damage == s.Damage { // else there is news, which gets a mail of its own
					now.DamageMailed = now.Damage.Any()
				}
			})
		})
	}
	if err := st.Update(func(now *backup.State) {
		if now.Damage == s.Damage {
			now.DamageMailed, now.DamageListed = now.DamageMailed && on, on
		}
	}); err != nil {
		log.Printf("backup state: %v", err)
	}
}

// warn sends a system mail with the address of the pages. Once it is out sent notes that; until then, also after a
// restart, the warning stays due. One that could not be sent is tried again after warnPause.
func (e *Engine) warn(cfg config.Config, now time.Time, subject, body string, sent func() error) {
	if e.BaseURL != nil {
		if base := e.BaseURL(); base != "" {
			body += "\n" + base + "/settings.html\n"
		}
	}
	set := func(w warning) {
		e.warnMu.Lock()
		e.warns[subject] = w
		e.warnMu.Unlock()
	}
	can := canMail(cfg)
	set(warning{out: can})
	e.systemThen(Entry{Time: now, Rule: RuleSystem, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg,
		mailer.Message{Subject: i18n.T(cfg.Language, subject), Text: body}, func(done bool) {
			switch {
			case !can || done && !e.Store.Get().Mail.Send: // only listed, or mails were switched off meanwhile
				set(warning{})
			case !done:
				set(warning{again: now.Add(warnPause)})
			default:
				if err := sent(); err != nil {
					log.Printf("backup state: %v", err)
				}
				set(warning{})
			}
		})
}
