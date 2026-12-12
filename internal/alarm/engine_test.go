package alarm

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/tracker"
)

const hLat, hLon = 50.0, 8.0

type rig struct {
	t      *testing.T
	e      *Engine
	store  *config.Store
	mu     sync.Mutex
	mails  []string // subjects
	bodies []string
	htmls  []string // HTML part, "" for plain text mails
	log    []Entry
	failN  int // number of sends that fail first
	sleeps []time.Duration
	now    time.Time
}

func newRig(t *testing.T, rules ...config.AlarmRule) *rig {
	t.Helper()
	st, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := st.Get()
	c.Language = "de"
	lat, lon := hLat, hLon
	c.House = config.House{Lat: &lat, Lon: &lon}
	c.Alarm.Rules = rules
	c.Mail.Recipients = []string{"a@example.org"}
	c.Mail.User = "u@example.org"
	if err := st.Update(c); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, store: st, now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
	e := NewEngine(st)
	e.Send = func(s mailer.Settings, to []string, m mailer.Message) error {
		subj, body := m.Subject, m.Text
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.failN > 0 {
			r.failN--
			return errors.New("server unreachable")
		}
		r.mails = append(r.mails, subj)
		r.bodies = append(r.bodies, body)
		r.htmls = append(r.htmls, m.HTML)
		// the weekly summary shows its icon, the alarm mail has no pictures
		if strings.Contains(m.HTML, "cid:") != (len(m.Images) == 1) {
			r.t.Errorf("HTML mail %q with %d images", subj, len(m.Images))
		}
		return nil
	}
	e.Log = func(en Entry) { r.mu.Lock(); r.log = append(r.log, en); r.mu.Unlock() }
	e.Sleep = func(ctx context.Context, d time.Duration) bool {
		r.mu.Lock()
		r.sleeps = append(r.sleeps, d)
		r.mu.Unlock()
		return true
	}
	r.e = e
	return r
}

func rule(name string) config.AlarmRule {
	return config.AlarmRule{Name: name, Enabled: true, RadiusKm: 5, HeightFromM: 0, HeightToM: 2000, LockoutMin: 30}
}

// plane at dLat degrees north of the house, geometric altitude chosen for height m above house.
func (r *rig) plane(hex string, dLat, heightM float64) tracker.Track {
	ft := heightM / 0.3048
	lat, lon := hLat+dLat, hLon
	return tracker.Track{
		Aircraft: adsb.Aircraft{Hex: hex, Flight: "DLH" + hex[:3], AltGeom: &ft, AltBaro: &ft, Lat: &lat, Lon: &lon, Category: "A3", Squawk: "1000"},
		PosTime:  r.now, LastSeen: r.now,
	}
}

func (r *rig) tick(tr ...tracker.Track) {
	r.e.Tick(tr, r.now)
	r.e.wg.Wait()
}

func (r *rig) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.mails) }

func TestOneMailPerPassWithLockout(t *testing.T) {
	r := newRig(t, rule("Nah"))
	r.tick(r.plane("aaaaaa", 0.01, 500)) // ~1.1 km inside
	if r.count() != 1 || !strings.HasPrefix(r.mails[0], "ADS-B Alarm: DLHaaa") {
		t.Fatalf("mails %v", r.mails)
	}
	for i := 0; i < 5; i++ { // staying inside: nothing more
		r.now = r.now.Add(time.Second)
		r.tick(r.plane("aaaaaa", 0.01, 500))
	}
	r.now = r.now.Add(time.Second)
	r.tick(r.plane("aaaaaa", 0.2, 500)) // leaves
	r.now = r.now.Add(time.Second)
	r.tick(r.plane("aaaaaa", 0.01, 500)) // returns inside lockout
	if r.count() != 1 {
		t.Fatalf("re-entry inside lockout mailed: %v", r.mails)
	}
	r.now = r.now.Add(time.Second)
	r.tick(r.plane("aaaaaa", 0.2, 500))
	r.now = r.now.Add(31 * time.Minute) // lockout over and outside
	r.tick(r.plane("aaaaaa", 0.2, 500))
	r.now = r.now.Add(time.Second)
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 2 {
		t.Fatalf("expected second mail after leaving + lockout, got %v", r.mails)
	}
}

func TestStayingInsideAfterLockoutDoesNotRepeat(t *testing.T) {
	r := newRig(t, rule("Nah"))
	in := r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	r.now = r.now.Add(2 * time.Hour)
	in = r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	if r.count() != 1 {
		t.Errorf("mailed again without leaving: %v", r.mails)
	}
}

func TestLockoutSurvivesTrackExpiry(t *testing.T) {
	r := newRig(t, rule("Nah"))
	in := r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	r.now = r.now.Add(time.Minute)
	r.tick() // track gone
	r.now = r.now.Add(time.Minute)
	in = r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	if r.count() != 1 {
		t.Errorf("mailed again within lockout after reappearing: %v", r.mails)
	}
	if len(r.e.state) != 1 {
		t.Errorf("state %d", len(r.e.state))
	}
	r.now = r.now.Add(time.Hour)
	r.tick() // lockout over, aircraft gone: state dropped
	if len(r.e.state) != 0 {
		t.Errorf("state not pruned: %d", len(r.e.state))
	}
}

func TestStalePositionKeepsInside(t *testing.T) {
	r := newRig(t, rule("Nah"))
	in := r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	stale := r.plane("aaaaaa", 0.2, 500)
	stale.PosTime = r.now.Add(-time.Minute)
	r.now = r.now.Add(time.Second)
	r.tick(stale) // stale position outside: ignored
	r.now = r.now.Add(31 * time.Minute)
	in = r.plane("aaaaaa", 0.01, 500)
	r.tick(in)
	if r.count() != 1 {
		t.Errorf("stale position wrongly counted as leaving: %v", r.mails)
	}
}

func TestFilters(t *testing.T) {
	mk := func(f func(*config.AlarmRule)) config.AlarmRule { x := rule("R"); f(&x); return x }
	cases := []struct {
		name string
		r    config.AlarmRule
		mod  func(*tracker.Track)
		want bool
	}{
		{"match", rule("R"), nil, true},
		{"disabled", mk(func(x *config.AlarmRule) { x.Enabled = false }), nil, false},
		{"too high", rule("R"), func(t *tracker.Track) { ft := 9000.0; t.AltGeom, t.AltBaro = &ft, &ft }, false},
		{"too low", mk(func(x *config.AlarmRule) { x.HeightFromM = 600 }), nil, false},
		{"too far", rule("R"), func(t *tracker.Track) { l := hLat + 0.5; t.Lat = &l }, false},
		{"ground", rule("R"), func(t *tracker.Track) { t.Ground = true }, false},
		{"no height", rule("R"), func(t *tracker.Track) { t.AltGeom, t.AltBaro = nil, nil }, false},
		{"category ok", mk(func(x *config.AlarmRule) { x.Category = "a3" }), nil, true},
		{"category no", mk(func(x *config.AlarmRule) { x.Category = "A7" }), nil, false},
		{"hex ok", mk(func(x *config.AlarmRule) { x.Hex = []string{"BBBBBB", "AAAAAA"} }), nil, true},
		{"hex no", mk(func(x *config.AlarmRule) { x.Hex = []string{"111111"} }), nil, false},
		{"callsign ok", mk(func(x *config.AlarmRule) { x.Callsign = "dlh*" }), nil, true},
		{"callsign no", mk(func(x *config.AlarmRule) { x.Callsign = "RYR*" }), nil, false},
		{"emergency no", mk(func(x *config.AlarmRule) { x.EmergencyOnly = true }), nil, false},
		{"emergency squawk", mk(func(x *config.AlarmRule) { x.EmergencyOnly = true }), func(t *tracker.Track) { t.Squawk = "7700" }, true},
		{"emergency status", mk(func(x *config.AlarmRule) { x.EmergencyOnly = true }), func(t *tracker.Track) { t.Emergency = "general" }, true},
	}
	for _, c := range cases {
		r := newRig(t)
		tr := r.plane("aaaaaa", 0.01, 500)
		if c.mod != nil {
			c.mod(&tr)
		}
		got := Match(c.r, &tr, r.now, hLat, hLon) && c.r.Enabled
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestEngineIgnoresDisabledRuleAndMissingHouse(t *testing.T) {
	d := rule("Aus")
	d.Enabled = false
	r := newRig(t, d)
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 0 {
		t.Error("disabled rule mailed")
	}
	st, _ := config.Open(t.TempDir()) // house not set
	e := NewEngine(st)
	e.Send = func(mailer.Settings, []string, mailer.Message) error { t.Error("sent without house"); return nil }
	tr := r.plane("aaaaaa", 0.01, 500)
	e.Tick([]tracker.Track{tr}, r.now)
}

func TestTwoRulesTwoMails(t *testing.T) {
	r := newRig(t, rule("Eins"), rule("Zwei"))
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 2 {
		t.Errorf("mails %v", r.mails)
	}
}

// The mail names the aircraft with what Lookup knows; the alert log keeps the callsign.
func TestMailWithAircraftData(t *testing.T) {
	cases := []struct {
		name          string
		callsign      string
		lookup        func(string) (string, string, string, string)
		subject, log  string
		want, notWant []string
	}{
		{
			name: "registration", callsign: "CHX12",
			lookup:  func(string) (string, string, string, string) { return "D-HXYZ", "EC35", "Example Operator", "" },
			subject: "CHX12 / D-HXYZ", log: "CHX12",
			want: []string{"Rufzeichen: CHX12\n", "Kennzeichen: D-HXYZ\n", "Typ: EC35\n",
				"Betreiber: Example Operator\n", "Einsatz: Behörde\n", "Hex: AAAAAA\n"},
		},
		{
			name: "same", callsign: "DEX12",
			lookup:  func(string) (string, string, string, string) { return "D-EX12", "", "", "" },
			subject: "D-EX12", log: "DEX12",
			want:    []string{"Rufzeichen: DEX12\n", "Kennzeichen: D-EX12\n"},
			notWant: []string{"Typ:", "Betreiber:", "Einsatz:"},
		},
		{
			name: "no callsign", callsign: "",
			lookup:  func(string) (string, string, string, string) { return "D-EABC", "C172", "", "10" },
			subject: "D-EABC", log: "AAAAAA",
			want: []string{"Rufzeichen: unbekannt\n", "Kennzeichen: D-EABC\n", "Einsatz: Militär\n"},
		},
		{
			name: "unknown registration", callsign: "DLH123",
			lookup:  func(string) (string, string, string, string) { return "", "", "", "" },
			subject: "DLH123", log: "DLH123",
			want:    []string{"Kennzeichen: unbekannt\n"},
			notWant: []string{"Typ:", "Betreiber:", "Einsatz:"},
		},
		{
			name: "no lookup", callsign: "",
			subject: "AAAAAA", log: "AAAAAA",
			want:    []string{"Rufzeichen: unbekannt\n", "Kennzeichen: unbekannt\n"},
			notWant: []string{"Typ:", "Betreiber:", "Einsatz:"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rule("Nah"))
			r.e.Lookup = c.lookup
			p := r.plane("aaaaaa", 0.01, 500)
			p.Flight = c.callsign
			r.tick(p)
			if r.count() != 1 {
				t.Fatalf("mails %v", r.mails)
			}
			if want := "ADS-B Alarm: " + c.subject + " – "; !strings.HasPrefix(r.mails[0], want) {
				t.Errorf("subject %q, want prefix %q", r.mails[0], want)
			}
			// The label column is as wide as the longest label, so ignore its padding.
			body := regexp.MustCompile(`: +`).ReplaceAllString(r.bodies[0], ": ")
			for _, w := range c.want {
				if !strings.Contains(body, w) {
					t.Errorf("body lacks %q:\n%s", w, r.bodies[0])
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(body, w) {
					t.Errorf("body must not contain %q:\n%s", w, r.bodies[0])
				}
			}
			if c.name == "registration" {
				if l := r.log[0]; l.Callsign != "CHX12" || l.Registration != "D-HXYZ" || l.Einsatz != "gov" || l.EinsatzGrund == "" {
					t.Errorf("log values: %+v", l)
				}
			}
			if len(r.log) != 1 || r.log[0].Aircraft != c.log {
				t.Errorf("log %+v, want aircraft %q", r.log, c.log)
			}
		})
	}
}

// The digest mail names the suppressed aircraft like the subject does.
func TestSummaryUsesRegistration(t *testing.T) {
	r := newRig(t, rule("Nah"))
	c := r.store.Get()
	c.Mail.MaxPerHour = 1
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	r.e.Lookup = func(hex string) (string, string, string, string) { return "D-E" + strings.ToUpper(hex[:3]), "", "", "" }
	r.tick(r.plane("aaaaaa", 0.01, 500), r.plane("bbbbbb", 0.01, 500))
	r.now = r.now.Add(61 * time.Minute)
	r.tick()
	if r.count() != 2 || !strings.Contains(r.bodies[1], "DLHbbb / D-EBBB  (Regel: Nah)") {
		t.Fatalf("summary: %v %v", r.mails, r.bodies)
	}
}

func TestHourlyLimitAndSummary(t *testing.T) {
	r := newRig(t, rule("Nah"))
	c := r.store.Get()
	c.Mail.MaxPerHour = 2
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	r.tick(r.plane("aaaaaa", 0.01, 500), r.plane("bbbbbb", 0.01, 500), r.plane("cccccc", 0.01, 500), r.plane("dddddd", 0.01, 500))
	if r.count() != 2 {
		t.Fatalf("limit not applied: %v", r.mails)
	}
	var supp int
	for _, l := range r.log {
		if l.Status == StatusSuppressed {
			supp++
		}
	}
	for _, l := range r.log {
		if l.Status == StatusSuppressed && l.Callsign == "" {
			t.Errorf("suppressed entry without callsign: %+v", l)
		}
	}
	if supp != 2 {
		t.Errorf("suppressed log entries: %d", supp)
	}
	r.now = r.now.Add(30 * time.Minute)
	r.tick() // still limited: no summary yet
	if r.count() != 2 {
		t.Fatalf("summary sent while limit is full: %v", r.mails)
	}
	r.now = r.now.Add(31 * time.Minute)
	r.tick()
	if r.count() != 3 || r.mails[2] != "ADS-B Alarm: 2 weitere Alarme unterdrückt" {
		t.Fatalf("summary missing: %v", r.mails)
	}
	r.now = r.now.Add(time.Minute)
	r.tick()
	if r.count() != 3 {
		t.Error("summary repeated")
	}
}

func TestRetriesThenSuccess(t *testing.T) {
	r := newRig(t, rule("Nah"))
	r.failN = 2
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 1 {
		t.Fatalf("mails %v", r.mails)
	}
	if len(r.sleeps) != 2 || r.sleeps[0] != 30*time.Second || r.sleeps[1] != 2*time.Minute {
		t.Errorf("sleeps %v", r.sleeps)
	}
	var st []string
	for _, l := range r.log {
		st = append(st, l.Status)
	}
	if strings.Join(st, ",") != "error,error,sent" || r.log[2].Attempt != 3 {
		t.Errorf("log %v", st)
	}
}

func TestGivesUpAfterThreeRetries(t *testing.T) {
	r := newRig(t, rule("Nah"))
	r.failN = 100
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 0 || len(r.sleeps) != 3 || r.sleeps[2] != 10*time.Minute {
		t.Fatalf("mails %v sleeps %v", r.mails, r.sleeps)
	}
	last := r.log[len(r.log)-1]
	if len(r.log) != 4 || last.Status != StatusGaveUp || last.Attempt != 4 || !strings.Contains(last.Error, "unreachable") {
		t.Errorf("log %+v", r.log)
	}
}

func TestNoRecipientsIsLoggedNotSent(t *testing.T) {
	r := newRig(t, rule("Nah"))
	c := r.store.Get()
	c.Mail.Recipients = nil
	r.store.Update(c)
	r.tick(r.plane("aaaaaa", 0.01, 500))
	if r.count() != 0 || len(r.log) != 1 || r.log[0].Status != StatusNoRecipient {
		t.Errorf("%v %+v", r.mails, r.log)
	}
}

func TestCloseCancelsPendingRetry(t *testing.T) {
	r := newRig(t, rule("Nah"))
	r.failN = 100
	r.e.Sleep = nil // real timers: first retry would wait 30 s
	r.e.Tick([]tracker.Track{r.plane("aaaaaa", 0.01, 500)}, r.now)
	done := make(chan struct{})
	go func() { r.e.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not stop the retry wait")
	}
}

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"DLH*", "DLH123", true}, {"dlh*", "DLH123", true}, {"*123", "DLH123", true}, {"D*H1*3", "DLH123", true},
		{"DLH", "DLH123", false}, {"DLH123", "dlh123 ", true}, {"*", "", true}, {"*X*", "ABC", false}, {"A*B*C", "ACB", false},
	}
	for _, c := range cases {
		if got := GlobMatch(c.p, c.s); got != c.want {
			t.Errorf("GlobMatch(%q,%q)=%v", c.p, c.s, got)
		}
	}
}

func TestMailsOffLogsOnly(t *testing.T) {
	r := newRig(t, rule("Low"))
	c := r.store.Get()
	if !c.Mail.Send {
		t.Fatal("sending must be on by default")
	}
	c.Mail.Send = false
	c.Mail.MaxPerHour = 1
	c.Alarm.SystemAlarms = true
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	r.tick(r.plane("abc001", 0.01, 500), r.plane("abc002", 0.01, 500))
	r.e.SystemTick(false, r.now.Add(-time.Hour), "", r.now)
	r.e.DBTick(true, r.now.Add(-time.Hour), "", r.now)
	r.e.wg.Wait()
	if len(r.mails) != 0 || len(r.e.suppressed) != 0 {
		t.Fatalf("mails %v, suppressed %d", r.mails, len(r.e.suppressed))
	}
	if len(r.log) != 4 {
		t.Fatalf("log entries: %+v", r.log)
	}
	for _, en := range r.log {
		if en.Status != StatusMailOff {
			t.Errorf("status %q", en.Status)
		}
	}
}
