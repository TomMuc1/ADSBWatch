package alarm

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// sampleWeek has the invented figures of tools/wochenmail/vorlage.html; bad turns on every
// red case of vorlage-fehler.html.
func sampleWeek(bad bool) WeekReport {
	mon := time.Date(2026, 11, 23, 0, 0, 0, 0, berlin)
	at := func(day, h, m int) time.Time { return mon.Add(time.Duration(day)*24*time.Hour + time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	r := WeekReport{From: mon, To: mon.AddDate(0, 0, 7),
		Week:         store.Figures{Passes: 134, Aircraft: 97, Gov: 1, Alarms: 11},
		Prev:         store.Figures{Passes: 121, Aircraft: 88, Mil: 2, Gov: 1, Alarms: 7},
		PassesPerDay: [7]int{18, 22, 15, 25, 21, 14, 19},
		Items: []store.WeekItem{
			{FirstTS: at(1, 14, 32), Callsign: "CHX44", Registration: "D-HZAB", TypeCode: "H135", Einsatz: "gov"},
			{FirstTS: at(0, 7, 10), AlarmTS: at(0, 7, 18), Callsign: "DLH4AB", Registration: "D-AINX", TypeCode: "A320", Rule: "Tiefflug"},
			{FirstTS: at(2, 11, 0), AlarmTS: at(2, 11, 5), Registration: "D-EXYZ", TypeCode: "C172", Rule: "Über dem Haus"},
			{FirstTS: at(3, 16, 40), AlarmTS: at(3, 16, 47), Callsign: "EWG7KP", Registration: "D-ABKQ", TypeCode: "A320", Rule: "Tiefflug"},
			{FirstTS: at(5, 10, 20), AlarmTS: at(5, 10, 22), Registration: "D-HMUE", TypeCode: "EC35", Rule: "Hubschrauber"},
		},
		MoreItems:     7,
		Reception:     Reception{fp(263000), fp(148000), fp(1080)},
		PrevReception: Reception{fp(251000), fp(142000), fp(1120)},
		RangePerDay:   [7]*float64{fp(212000), fp(248000), fp(195000), fp(263000), fp(231000), fp(204000), fp(219000)},
		Reach:         Reachability{Outages: 1, Down: 14 * time.Minute, Percent: 99.86},
		Pi: PiWeek{DeviceWeek: DeviceWeek{fp(52.4), fp(41.8), fp(9), fp(64)}, MemMax: fp(38),
			Disk:         store.DiskInfo{FreeBytes: 24.3e9, TotalBytes: 28.7e9},
			Undervoltage: 1, LastUndervoltage: at(3, 14, 20)},
		Receiver: DeviceWeek{fp(58.1), fp(47.2), fp(31), fp(78)},
	}
	if bad {
		r.Reach = Reachability{Outages: 3, Down: 6*time.Hour + 32*time.Minute, Percent: 96.1}
		r.Pi.DeviceWeek.TempMax, r.Pi.DeviceWeek.TempAvg = fp(74.6), fp(58.3)
		r.Pi.Disk.FreeBytes = 2.1e9
		r.Pi.Undervoltage = 5
		r.Receiver.TempMax, r.Receiver.TempAvg = fp(81.2), fp(63.0)
	}
	return r
}

func weekEngine(t *testing.T) *Engine {
	r := newRig(t)
	r.e.BaseURL = func() string { return "http://192.168.1.10:8090" }
	r.e.Version = "1.10.0"
	return r.e
}

// Writes both cases with the icon inline when ADSBWATCH_WEEKMAIL_OUT names a folder, to put
// them next to the templates in a browser.
func TestWeekMailSamples(t *testing.T) {
	e := weekEngine(t)
	for _, c := range []struct {
		name string
		bad  bool
	}{{"weekmail.html", false}, {"weekmail-red.html", true}} {
		m := e.weekMessage("de", "metric", sampleWeek(c.bad))
		if len(m.Images) != 1 || !strings.Contains(m.HTML, `src="cid:`+m.Images[0].CID+`"`) {
			t.Fatalf("%s: icon not referenced", c.name)
		}
		for _, want := range []string{"23. – 29. November 2026", "Vorwoche 121", "Militär 0 · Behörde 1 · Vorwoche 3",
			"Di 24.11. · 14:32", "CHX44 · D-HZAB · H135", "Einsatz Behörde", "und 7 weitere Alarme",
			"263\u00a0km", "1.080", "Mo", "So", "Statistik öffnen", "ADSBWatch 1.10.0 jeden Montag um 8:00"} {
			if !strings.Contains(m.HTML, want) {
				t.Errorf("%s: HTML without %q", c.name, want)
			}
		}
		for _, want := range []string{"Überflüge: 134 (Vorwoche 121)", "Größte Reichweite: 263 km (Vorwoche 251 km)",
			"Empfänger erreichbar: 99,8 % · 1 Ausfall, 14 min", "Mo 18 · Di 22", "Statistik öffnen: http://192.168.1.10:8090/stats.html"} {
			if !c.bad && !strings.Contains(m.Text, want) {
				t.Errorf("%s: text without %q:\n%s", c.name, want, m.Text)
			}
		}
		if c.bad {
			for _, want := range []string{"96,1\u00a0% · 3 Ausfälle, zusammen 6 Std 32 min", "Unterspannung 5-mal, zuletzt Do 26.11. · 14:20",
				"2,1\u00a0GB von 28,7\u00a0GB frei"} {
				if !strings.Contains(m.HTML, want) {
					t.Errorf("%s: HTML without %q", c.name, want)
				}
			}
			if n := strings.Count(m.HTML, "color:#c62828"); n != 5 {
				t.Errorf("%s: %d red values, want 5", c.name, n)
			}
		} else if n := strings.Count(m.HTML, "color:#c62828"); n != 1 { // the undervoltage
			t.Errorf("%s: %d red values, want 1", c.name, n)
		}
		if dir := os.Getenv("ADSBWATCH_WEEKMAIL_OUT"); dir != "" {
			html := strings.Replace(m.HTML, "cid:"+mailIconCID, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(MailIcon), 1)
			if err := os.WriteFile(filepath.Join(dir, c.name), []byte(html), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, strings.TrimSuffix(c.name, ".html")+".txt"), []byte(m.Text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The same red week in every language, to check lengths, numbers and plurals by eye.
	if dir := os.Getenv("ADSBWATCH_WEEKMAIL_OUT"); dir != "" {
		for _, lang := range i18n.Langs {
			m := e.weekMessage(lang, "metric", sampleWeek(true))
			html := strings.Replace(m.HTML, "cid:"+mailIconCID, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(MailIcon), 1)
			if err := os.WriteFile(filepath.Join(dir, "weekmail-"+lang+".html"), []byte(html), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "weekmail-"+lang+".txt"), []byte(m.Subject+"\n\n"+m.Text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func redRows(v weekView) map[string]bool {
	red := map[string]bool{}
	for _, d := range v.Devices {
		for _, r := range d.Rows {
			if r.Red {
				red[d.Title+"/"+r.Label] = true
			}
		}
	}
	return red
}

func TestWeekMailLimits(t *testing.T) {
	e := weekEngine(t)
	r := sampleWeek(false)
	r.Pi.Undervoltage = 0
	r.Pi.TempMax, r.Receiver.TempMax = fp(69.9), fp(69.9)
	r.Pi.Disk = store.DiskInfo{FreeBytes: 10, TotalBytes: 100}
	r.Reach = Reachability{Outages: 2, Down: time.Hour, Percent: 99.4}
	r.Pi.CPUMax, r.Pi.MemMax = fp(100), fp(100) // never red
	v := e.weekView("en", "metric", r)
	if red := redRows(v); len(red) != 0 || v.ReachRed {
		t.Fatalf("below the limits: %v reach %v", red, v.ReachRed)
	}
	if v.Devices[0].Rows[len(v.Devices[0].Rows)-1].Value != "OK" {
		t.Errorf("power without undervoltage: %+v", v.Devices[0].Rows)
	}
	r.Pi.TempMax, r.Receiver.TempMax = fp(70), fp(70)
	r.Pi.Disk = store.DiskInfo{FreeBytes: 99, TotalBytes: 1000} // 9.9 %
	r.Reach.Down = 61 * time.Minute
	v = e.weekView("en", "metric", r)
	red := redRows(v)
	for _, k := range []string{"This Raspberry Pi (ADSBWatch)/Temperature", "Receiver/Temperature", "This Raspberry Pi (ADSBWatch)/Memory card"} {
		if !red[k] {
			t.Errorf("%s not red: %v", k, red)
		}
	}
	if len(red) != 3 || !v.ReachRed {
		t.Errorf("at the limits: %v reach %v", red, v.ReachRed)
	}
}

func TestWeekMailMissingValues(t *testing.T) {
	e := weekEngine(t)
	e.BaseURL = nil
	r := sampleWeek(false)
	r.Receiver = DeviceWeek{}
	r.Pi.DeviceWeek, r.Pi.MemMax = DeviceWeek{}, nil
	r.Pi.Disk = store.DiskInfo{Error: "x"}
	r.Reception.Msgs, r.PrevReception.RangeMax = nil, nil
	r.RangePerDay = [7]*float64{}
	r.Items, r.MoreItems = nil, 0
	r.Reach = Reachability{Percent: 100}
	m := e.weekMessage("en", "aviation", r)
	v := e.weekView("en", "aviation", r)
	if len(v.Devices) != 1 || len(v.Devices[0].Rows) != 1 || !v.Devices[0].Rows[0].Last {
		t.Errorf("devices %+v", v.Devices)
	}
	if len(v.RecTiles) != 2 || v.RecTiles[0].Sub != "" || v.RecTiles[0].Value != "142\u00a0NM" {
		t.Errorf("reception %+v", v.RecTiles)
	}
	for _, s := range []string{"Receiver\n", "Temperature", "Memory card", "Messages/s", "per day (NM)", "stats.html", "Open statistics"} {
		if strings.Contains(m.Text, s) || strings.Contains(m.HTML, s) {
			t.Errorf("%q shown without a value", s)
		}
	}
	for _, s := range []string{"100 % · no outages", "No missions or alerts", "23–29 November 2026"} {
		if !strings.Contains(m.Text, s) {
			t.Errorf("text without %q:\n%s", s, m.Text)
		}
	}
}

func TestWeekPeriodAndNumbers(t *testing.T) {
	f := newWeekFmt("de", "metric", berlin)
	d := func(y, m, day int) time.Time { return time.Date(y, time.Month(m), day, 0, 0, 0, 0, berlin) }
	for _, c := range []struct {
		lang       string
		first, end time.Time
		want       string
	}{
		{"de", d(2026, 11, 30), d(2026, 12, 6), "30. November – 6. Dezember 2026"},
		{"en", d(2026, 12, 28), d(2027, 1, 3), "28 December 2026 – 3 January 2027"},
		{"es", d(2026, 11, 23), d(2026, 11, 29), "23 – 29 de noviembre de 2026"},
		{"fr", d(2026, 11, 23), d(2026, 11, 29), "23 – 29 novembre 2026"},
	} {
		if got := newWeekFmt(c.lang, "metric", berlin).period(c.first, c.end); got != c.want {
			t.Errorf("%s: %q, want %q", c.lang, got, c.want)
		}
	}
	for v, want := range map[float64]string{0: "0", 999: "999", 1080: "1.080", 1234567.25: "1.234.567"} {
		if got := f.num(v, 0); got != want {
			t.Errorf("%v: %q", v, got)
		}
	}
	if got := newWeekFmt("fr", "metric", berlin).num(1080.5, 1); got != "1\u202f080,5" {
		t.Errorf("fr %q", got)
	}
	if got := f.num(52.44, 1); got != "52,4" {
		t.Errorf("decimal %q", got)
	}
	if got := f.duration(59*time.Minute + 40*time.Second); got != "1 Std 0 min" {
		t.Errorf("duration %q", got)
	}
}
