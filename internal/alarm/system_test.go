package alarm

import (
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/mailer"
)

func TestSystemAlarmOfflineAndOnline(t *testing.T) {
	r := newRig(t) // OfflineMinutes default 5
	since := r.now
	r.e.SystemTick(false, since, "timeout", since.Add(4*time.Minute))
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Fatal("offline mail before the limit")
	}
	r.e.SystemTick(false, since, "timeout", since.Add(5*time.Minute))
	r.e.SystemTick(false, since, "timeout", since.Add(6*time.Minute)) // no repeat
	r.e.wg.Wait()
	if r.count() != 1 || r.mails[0] != "ADS-B System: Empfänger offline" {
		t.Fatalf("mails %v", r.mails)
	}
	r.e.SystemTick(true, time.Time{}, "", since.Add(10*time.Minute))
	r.e.SystemTick(true, time.Time{}, "", since.Add(11*time.Minute)) // no repeat
	r.e.wg.Wait()
	if r.count() != 2 || r.mails[1] != "ADS-B System: Empfänger wieder online" {
		t.Fatalf("mails %v", r.mails)
	}
	if r.log[0].Rule != RuleSystem {
		t.Errorf("log %+v", r.log[0])
	}
}

func TestSystemAlarmSkipsFreshStartAndDisabled(t *testing.T) {
	r := newRig(t)
	long := r.now.Add(time.Hour)
	r.e.SystemTick(false, time.Time{}, "", long) // no attempt yet
	r.e.SystemTick(true, time.Time{}, "", long)  // online, nothing pending
	c := r.store.Get()
	c.Alarm.SystemAlarms = false
	r.store.Update(c)
	r.e.SystemTick(false, r.now, "x", long) // disabled
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Errorf("mails %v", r.mails)
	}
}

func TestSystemAlarmNeedsNoOnlineMailWhenNeverAlerted(t *testing.T) {
	r := newRig(t)
	r.e.SystemTick(false, r.now, "x", r.now.Add(time.Minute)) // short outage
	r.e.SystemTick(true, time.Time{}, "", r.now.Add(2*time.Minute))
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Errorf("mails %v", r.mails)
	}
}

func TestProtocolLimit(t *testing.T) {
	p := NewProtocol(3)
	for _, n := range []string{"a", "b", "c", "d"} {
		p.Add(Entry{Rule: n})
	}
	if l := p.List(); len(l) != 3 || l[0].Rule != "d" || l[2].Rule != "b" {
		t.Fatalf("list %+v", l)
	}
}

// System alarms or mails that are switched on during an outage: the mail follows, once.
func TestOfflineMailFollows(t *testing.T) {
	for _, what := range []string{"system alarms", "mails"} {
		r := newRig(t)
		r.e.Event = func(time.Time, string, string) {}
		set := func(on bool) {
			c := r.store.Get()
			if what == "mails" {
				c.Mail.Send = on
			} else {
				c.Alarm.SystemAlarms = on
			}
			if err := r.store.Update(c); err != nil {
				t.Fatal(err)
			}
		}
		since, now := r.now, r.now.Add(time.Hour)
		tick := func(online bool, want int) {
			t.Helper()
			for i := 0; i < 3; i++ {
				now = now.Add(time.Second)
				r.e.EventTick(online, since, false, now)
				r.e.SystemTick(online, since, "", now)
				r.e.DBTick(!online, since, "", now)
			}
			if r.e.wg.Wait(); r.count() != want {
				t.Errorf("%s, online %v: %d mails, want %d", what, online, r.count(), want)
			}
		}
		set(false)
		tick(false, 0)
		set(true)
		tick(false, 2)
		tick(true, 4)
	}
}

func TestSystemAlarmDatabaseDownAndUp(t *testing.T) {
	r := newRig(t)
	since := r.now
	r.e.DBTick(true, since, "Laufwerk fehlt", since.Add(30*time.Second))
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Fatal("mail before the grace period")
	}
	r.e.DBTick(true, since, "Laufwerk fehlt", since.Add(DBGrace))
	r.e.DBTick(true, since, "Laufwerk fehlt", since.Add(2*DBGrace)) // no repeat
	r.e.wg.Wait()
	if r.count() != 1 || r.mails[0] != "ADS-B System: Datenbank nicht erreichbar" {
		t.Fatalf("mails %v", r.mails)
	}
	r.e.DBTick(false, time.Time{}, "", since.Add(5*time.Minute))
	r.e.DBTick(false, time.Time{}, "", since.Add(6*time.Minute)) // no repeat
	r.e.wg.Wait()
	if r.count() != 2 || r.mails[1] != "ADS-B System: Datenbank wieder erreichbar" {
		t.Fatalf("mails %v", r.mails)
	}
}

func TestSystemAlarmDatabaseShortOutageStaysQuiet(t *testing.T) {
	r := newRig(t)
	r.e.DBTick(true, r.now, "x", r.now.Add(10*time.Second))
	r.e.DBTick(false, time.Time{}, "", r.now.Add(20*time.Second))
	c := r.store.Get()
	c.Alarm.SystemAlarms = false
	r.store.Update(c)
	r.e.DBTick(true, r.now, "x", r.now.Add(time.Hour)) // disabled
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Errorf("mails %v", r.mails)
	}
}

// TestSystemMailsLanguages sends every system and summary mail in every language and prints
// them (-v); no placeholder or text key may remain.
func TestSystemMailsLanguages(t *testing.T) {
	for _, lang := range i18n.Langs {
		r := newRig(t, rule("Nah"))
		c := r.store.Get()
		c.Language, c.Mail.MaxPerHour = lang, 1
		if err := r.store.Update(c); err != nil {
			t.Fatal(err)
		}
		var all []string
		r.e.Send = func(_ mailer.Settings, _ []string, m mailer.Message) error {
			subj, body := m.Subject, m.Text
			r.mu.Lock()
			defer r.mu.Unlock()
			all = append(all, subj+"\n"+body)
			return nil
		}
		since := r.now
		step := func() { r.e.wg.Wait() }
		r.e.SystemTick(false, since, "timeout", since.Add(5*time.Minute))
		step()
		r.e.SystemTick(true, time.Time{}, "", since.Add(6*time.Minute))
		step()
		r.e.DBTick(true, since, "disk missing", since.Add(DBGrace))
		step()
		r.e.DBTick(false, time.Time{}, "", since.Add(2*DBGrace))
		step()
		r.tick(r.plane("aaaaaa", 0.01, 500), r.plane("bbbbbb", 0.01, 500))
		step()
		r.now = r.now.Add(2 * time.Hour)
		r.tick()
		step()
		if len(all) != 6 {
			t.Fatalf("%s: %d mails", lang, len(all))
		}
		for _, m := range all {
			if strings.Contains(m, "mail.") || strings.Contains(m, "fmt.") || strings.ContainsAny(m, "{}") {
				t.Errorf("%s: untranslated text:\n%s", lang, m)
			}
			t.Logf("[%s] %s", lang, m)
		}
	}
}
