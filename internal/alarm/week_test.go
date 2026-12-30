package alarm

import (
	"adsbwatch/internal/backup"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/store"
)

// fakeWeek answers from the protocol of the rig, like the alarm table.
type fakeWeek struct {
	r        *rig
	err      error
	from, to time.Time
}

func (f *fakeWeek) HasAlarm(rule string, since time.Time) (bool, error) {
	f.r.mu.Lock()
	defer f.r.mu.Unlock()
	for _, e := range f.r.log {
		if e.Rule == rule && e.Hex == "" && e.Status != StatusError && e.Status != StatusGaveUp && !e.Time.Before(since) { // like store.Writer
			return true, f.err
		}
	}
	return false, f.err
}

// Week records the span of the reported week (the later of the two calls).
func (f *fakeWeek) Week(r query.Range) (query.Week, error) {
	if r.From.After(f.from) {
		f.from, f.to = r.From, r.To
	}
	var w query.Week
	w.Stats.Passes = store.Figures{Passes: 12, Aircraft: 9, Mil: 2, Gov: 1, Alarms: 4}
	return w, f.err
}

func (f *fakeWeek) PassCount(from, to time.Time) (int, error) { return 2, f.err }

func (f *fakeWeek) WeekItems(from, to time.Time) ([]store.WeekItem, error) { return nil, f.err }

func (f *fakeWeek) KeyEvents(keys []string, from, to time.Time) ([]store.Event, *store.Event, error) {
	return nil, nil, f.err
}

func (f *fakeWeek) Disk() store.DiskInfo { return store.DiskInfo{} }

func weekRig(t *testing.T) (*rig, *fakeWeek, func(string)) {
	t.Helper()
	r := newRig(t)
	c := r.store.Get()
	c.Language, c.Timezone, c.Mail.Weekly = "en", "Europe/Berlin", true
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	r.e.BaseURL = func() string { return "http://192.168.1.10:8090" }
	src := &fakeWeek{r: r}
	loc := c.Location()
	tick := func(s string) {
		t.Helper()
		now, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		// The log entry carries the real time of the attempt; set it to the test time.
		n := len(r.log)
		if err := r.e.WeekTick(src, src, now); err != nil && src.err == nil {
			t.Fatal(err)
		}
		r.e.wg.Wait()
		r.mu.Lock()
		for i := n; i < len(r.log); i++ {
			r.log[i].Time = now
		}
		r.mu.Unlock()
	}
	return r, src, tick
}

func TestWeekSummary(t *testing.T) {
	r, src, tick := weekRig(t)
	// 2026-10-26 is the Monday after the end of summer time.
	tick("2026-10-26 07:59")
	if r.count() != 0 {
		t.Fatal("mailed before Monday 08:00")
	}
	tick("2026-10-26 08:00")
	tick("2026-10-26 08:01")
	if r.count() != 1 {
		t.Fatalf("mails %v", r.mails)
	}
	if got := src.to.Sub(src.from); got != 7*24*time.Hour+time.Hour {
		t.Errorf("week with the clock change lasts %v", got)
	}
	if src.from.Format("2006-01-02 15:04") != "2026-10-19 00:00" || src.to.Format("2006-01-02 15:04") != "2026-10-26 00:00" {
		t.Errorf("span %v – %v", src.from, src.to)
	}
	if r.mails[0] != "ADSBWatch weekly summary 19/10/2026 – 25/10/2026" {
		t.Errorf("subject %q", r.mails[0])
	}
	for _, want := range []string{"19–25 October 2026\n", "Overflights: 12 (Week before 12)\n",
		"Missions: 3 (Military 2 · Government 1 · Week before 3)\n", "Alerts: 4 (Week before 4)\n",
		"Overflights per day: Mon 2 · Tue 2", "http://192.168.1.10:8090/stats.html"} {
		if !strings.Contains(r.bodies[0], want) {
			t.Errorf("body lacks %q:\n%s", want, r.bodies[0])
		}
	}
	if h := r.htmls[0]; !strings.Contains(h, `src="cid:`) || !strings.Contains(h, "http://192.168.1.10:8090/stats.html") {
		t.Errorf("HTML part without icon or link:\n%s", h)
	}
	if e := r.log[0]; e.Rule != RuleSummary || e.Status != StatusSent {
		t.Errorf("entry %+v", e)
	}
	// After a restart only the log prevents a second mail.
	r.e.weekDone = time.Time{}
	tick("2026-11-01 23:59")
	if r.count() != 1 {
		t.Fatal("mailed twice in one week")
	}
	tick("2026-11-02 07:00")
	if r.count() != 1 {
		t.Fatal("mailed before Monday 08:00 of the next week")
	}
	tick("2026-11-04 15:00") // was off on Monday
	if r.count() != 2 {
		t.Fatalf("not caught up: %v", r.mails)
	}
}

func TestWeekSummaryOffOrNotPossible(t *testing.T) {
	r, src, tick := weekRig(t)
	src.err = errors.New("no database")
	tick("2026-11-30 09:00")
	if r.count() != 0 || len(r.log) != 0 {
		t.Fatal("mailed without database")
	}
	src.err = nil
	c := r.store.Get()
	c.Mail.Weekly = false
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	tick("2026-11-30 09:01")
	if len(r.log) != 0 {
		t.Fatal("sent although switched off")
	}
	c.Mail.Weekly, c.Mail.Send = true, false
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	tick("2026-11-30 09:02")
	if r.count() != 0 || len(r.log) != 1 || r.log[0].Status != StatusMailOff || r.log[0].Rule != RuleSummary {
		t.Fatalf("mails %v, log %+v", r.mails, r.log)
	}
}

// The week that is done is kept outside of the alert log, and a summary that could not be sent comes later.
func TestWeekSummaryKeptAndTriedAgain(t *testing.T) {
	r, _, tick := weekRig(t)
	r.e.Retry = []time.Duration{time.Second}
	st := &backup.StateFile{Path: filepath.Join(t.TempDir(), backup.StateName)}
	r.e.Backup = st
	r.mu.Lock()
	r.failN = 2 // both attempts
	r.mu.Unlock()
	tick("2026-10-26 08:00")
	if r.count() != 0 || st.Load().WeekDone != "" {
		t.Fatalf("mails %v, done %q", r.mails, st.Load().WeekDone)
	}
	tick("2026-10-26 08:01")
	tick("2026-10-26 10:59")
	if len(r.log) != 2 {
		t.Errorf("tried again without a pause: %d entries", len(r.log))
	}
	tick("2026-10-26 11:00")
	if r.count() != 1 || st.Load().WeekDone != "2026-10-26" {
		t.Fatalf("not tried again: %v, done %q", r.mails, st.Load().WeekDone)
	}
	// "Clear" empties the log and starts the service anew.
	r.log = nil
	r.e.weekDone = time.Time{}
	tick("2026-10-27 09:00")
	if r.count() != 1 {
		t.Error("mailed again after the log was cleared")
	}
	tick("2026-11-02 08:00")
	if r.count() != 2 {
		t.Error("nothing in the next week")
	}
}

// An alert rule that is called like the summary does not stand for it.
func TestWeekSummaryRuleOfTheSameName(t *testing.T) {
	r, _, tick := weekRig(t)
	r.log = []Entry{{Rule: RuleSummary, Hex: "3c6444", Status: StatusSent, Time: time.Date(2026, 10, 26, 6, 0, 0, 0, time.UTC)}}
	tick("2026-10-26 08:00")
	if r.count() != 1 {
		t.Error("no summary")
	}
}
