package alarm

import (
	"log"
	"math"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/store"
)

// Reception clearly worse than usual (SPEC 7). Both values have to be this much lower. Measured: at one station neither
// was ever more than 7 % lower in three weeks with Christmas, though the traffic was 31 % lower; signals weakened by
// 6 dB change them by a few per cent, by 20 dB (a loose cable, a dead amplifier) by 27 to 40 %.
const (
	worseBy     = 0.15
	worseChecks = 6                   // in a row, one per hour
	worseFor    = 14 * 24 * time.Hour // then this is the usual reception
	markBefore  = 7 * 24 * time.Hour  // a mark so long before may be the cause
)

// Event keys of ReceptionTick.
const (
	EventReceptionWorse     = "event.reception_worse"
	EventReceptionWorseMark = "event.reception_worse_mark"
	EventReceptionGood      = "event.reception_good"
)

// HealthSource compares the reception with the usual one (*query.Q).
type HealthSource interface {
	Health(n int) ([]query.Health, error)
}

// MarkSource has the marks in the reception curves (*store.Writer).
type MarkSource interface {
	Marks(from, to time.Time) ([]store.Mark, error)
}

// ReceptionTick reports when the reception becomes clearly worse than usual, and when it is good again: as a system
// event, on the reception page (backup.State.Worse) and, if set, by mail. Call it about once a minute; it looks
// once an hour. What it has reported is kept in st, all else follows from the stored figures. A mail that could not
// go out follows while the reception is worse.
func (e *Engine) ReceptionTick(q HealthSource, marks MarkSource, st *backup.StateFile, now time.Time) error {
	cfg := e.Store.Get()
	set := func(w backup.Worse) {
		if err := st.Update(func(s *backup.State) { s.Worse = w }); err != nil {
			log.Printf("backup state: %v", err)
		}
	}
	was := st.Load().Worse
	if !cfg.Alarm.Reception {
		if was.Since != 0 {
			set(backup.Worse{})
		}
		e.healthAt = time.Time{} // switched on again, it looks at once
		return nil
	}
	hour := now.Truncate(time.Hour)
	if hour.Equal(e.healthAt) || now.Sub(hour) < 2*time.Minute { // the last minute of the hour has to be counted
		return nil
	}
	hs, err := q.Health(worseChecks)
	if err != nil {
		return err
	}
	e.healthAt = hour
	if len(hs) == 0 {
		return nil
	}
	all := func(is func(h query.Health) bool) bool {
		for _, h := range hs {
			if !h.OK || !is(h) {
				return false
			}
		}
		return true
	}
	lang, loc := cfg.Language, cfg.Location()
	mail := func(subject, body string, then func(done bool)) {
		if e.BaseURL != nil {
			if base := e.BaseURL(); base != "" {
				body += "\n\n" + base + "/reception.html"
			}
		}
		e.systemThen(Entry{Time: now, Rule: RuleSystem, Aircraft: "-", Recipients: cfg.Mail.Recipients}, cfg,
			mailer.Message{Subject: i18n.T(lang, subject), Text: body + "\n"}, then)
	}
	// mailWorse sends the mail about w and notes in st that it is out, unless one is still on its way.
	mailWorse := func(w backup.Worse) {
		const subject = "mail.reception_worse.subject"
		sending := func(on bool) (was bool) {
			e.warnMu.Lock()
			defer e.warnMu.Unlock()
			was = e.warns[subject].out
			e.warns[subject] = warning{out: on}
			return was
		}
		if !cfg.Alarm.ReceptionMail || sending(true) {
			return
		}
		if now := st.Load().Worse; now.Since == w.Since && now.Mailed { // it went out since w was read
			sending(false)
			return
		}
		body := i18n.T(lang, "reception.worse", "range", w.RangeLess, "per_ac", w.PerAcLess, "time", stamp(lang, time.UnixMilli(w.Since).In(loc)))
		if w.Mark != "" {
			body += "\n" + i18n.T(lang, "reception.worse_mark", "mark", i18n.Unpack(lang, w.Mark))
		}
		mail(subject, body+"\n\n"+i18n.T(lang, "reception.worse_hint"), func(done bool) {
			if done && canMail(cfg) && e.Store.Get().Mail.Send { // else only listed
				if err := st.Update(func(s *backup.State) { s.Worse.Mailed = s.Worse.Mailed || s.Worse.Since == w.Since }); err != nil {
					log.Printf("backup state: %v", err)
				}
			}
			sending(false)
		})
	}
	if was.Since != 0 {
		if age := now.Sub(time.UnixMilli(was.At)); age >= worseFor || age < 0 {
			set(backup.Worse{}) // the usual now
			return nil
		}
		near := func(v, usual float64) bool { return v > usual*(1-worseBy/2) }
		if !all(func(h query.Health) bool { return near(h.Range, was.UsualRange) && near(h.PerAc, was.UsualPerAc) }) {
			if !was.Mailed && canMail(cfg) {
				mailWorse(was)
			}
			return nil
		}
		set(backup.Worse{})
		if e.Event != nil {
			e.Event(now, "info", i18n.PackKey(EventReceptionGood))
		}
		if was.Mailed && cfg.Alarm.ReceptionMail {
			mail("mail.reception_good.subject", i18n.T(lang, "mail.reception_good.body", "time", stamp(lang, time.UnixMilli(was.Since).In(loc))), func(bool) {})
		}
		return nil
	}
	low := func(v, usual float64) bool { return v <= usual*(1-worseBy) }
	if !all(func(h query.Health) bool { return low(h.Range, h.UsualRange) && low(h.PerAc, h.UsualPerAc) }) {
		return nil
	}
	h := hs[len(hs)-1]
	less := func(v, usual float64) int { return int(math.Round((1 - v/usual) * 100)) }
	// The median of 24 hours falls when about half of them are worse.
	since := hs[0].End.Add(-12 * time.Hour)
	w := backup.Worse{Since: since.UnixMilli(), At: now.UnixMilli(), UsualRange: h.UsualRange, UsualPerAc: h.UsualPerAc,
		RangeLess: less(h.Range, h.UsualRange), PerAcLess: less(h.PerAc, h.UsualPerAc)}
	if marks != nil { // the beginning is only known roughly
		if ms, err := marks.Marks(since.Add(-markBefore), hs[0].End); err != nil {
			log.Printf("marks: %v", err)
		} else if len(ms) > 0 {
			w.Mark = ms[len(ms)-1].Text
		}
	}
	set(w)
	args := []interface{}{"range", w.RangeLess, "per_ac", w.PerAcLess, "time", since.In(loc).Format("2006-01-02 15:04")}
	key := EventReceptionWorse
	if w.Mark != "" {
		key, args = EventReceptionWorseMark, append(args, "mark", w.Mark)
	}
	if e.Event != nil {
		e.Event(now, "warn", i18n.PackKey(key, args...))
	}
	mailWorse(w)
	return nil
}
