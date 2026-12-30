package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func TestAlarmLinkedToPass(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 30), Samples: []zone.Sample{sample(0, 900)}}})
	// Alarm of the same aircraft inside the pass, one for another aircraft, one system entry.
	w.AddAlarm(AlarmRec{Rule: "Tief", Aircraft: "DLH1", Hex: "abc123", TS: t0.Add(11 * time.Second), Trigger: t0.Add(10 * time.Second),
		Recipients: []string{"a@b.de", "c@d.de"}, Status: "Fehler", Attempt: 1, Error: "boom"})
	w.AddAlarm(AlarmRec{Rule: "Tief", Aircraft: "DLH1", Hex: "abc123", TS: t0.Add(45 * time.Second), Trigger: t0.Add(10 * time.Second),
		Recipients: []string{"a@b.de"}, Status: "gesendet", Attempt: 2})
	w.AddAlarm(AlarmRec{Rule: "Tief", Aircraft: "XYZ", Hex: "ffffff", TS: t0.Add(12 * time.Second), Trigger: t0.Add(10 * time.Second), Status: "gesendet", Attempt: 1})
	w.AddAlarm(AlarmRec{Rule: "System", Aircraft: "-", TS: t0.Add(13 * time.Second), Status: "gesendet", Attempt: 1})
	if err := w.Flush(t0.Add(50 * time.Second)); err != nil {
		t.Fatal(err)
	}
	list, err := newestAlarms(w, 10)
	if err != nil || len(list) != 4 {
		t.Fatalf("%v %v", err, list)
	}
	// newest first: gesendet attempt 2 (45 s)
	if list[0].Status != "gesendet" || list[0].Attempt != 2 || list[0].PassID == nil {
		t.Errorf("newest: %+v", list[0])
	}
	// Lowest altitude and smallest distance come from the pass; without one they are missing.
	var wantH, wantD float64
	if err := w.db.SQL.QueryRow(`SELECT min_height_m, min_dist_m FROM passes`).Scan(&wantH, &wantD); err != nil {
		t.Fatal(err)
	}
	if a := list[0]; a.MinHeightM == nil || *a.MinHeightM != wantH || a.MinDistM == nil || *a.MinDistM != wantD {
		t.Errorf("pass values: %v %v, want %v %v", a.MinHeightM, a.MinDistM, wantH, wantD)
	}
	if list[1].MinHeightM != nil || list[1].MinDistM != nil {
		t.Errorf("values without a pass: %+v", list[1])
	}
	if list[1].PassID != nil || list[2].PassID != nil {
		t.Errorf("unrelated alarms must not be linked: %+v %+v", list[1], list[2])
	}
	if list[3].Error != "boom" || len(list[3].Recipients) != 2 || !list[3].Trigger.Equal(t0.Add(10*time.Second)) {
		t.Errorf("first attempt: %+v", list[3])
	}
	if n := count(t, w.db, `SELECT alarm_sent FROM passes`); n != 1 {
		t.Errorf("alarm_sent = %d", n)
	}
	// A later zone update must not reset alarm_sent.
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 40)}})
	w.Flush(t0.Add(60 * time.Second))
	if n := count(t, w.db, `SELECT alarm_sent FROM passes`); n != 1 {
		t.Errorf("alarm_sent reset: %d", n)
	}
}

func TestAlarmNotSentKeepsFlagZero(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 30), Samples: []zone.Sample{sample(0, 900)}}})
	w.AddAlarm(AlarmRec{Rule: "R", Hex: "abc123", TS: t0.Add(time.Second), Trigger: t0.Add(time.Second), Status: "aufgegeben"})
	w.Flush(t0.Add(5 * time.Second))
	if n := count(t, w.db, `SELECT alarm_sent FROM passes`); n != 0 {
		t.Errorf("alarm_sent = %d", n)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM alarms WHERE pass_id IS NOT NULL`); n != 1 {
		t.Errorf("linked = %d", n)
	}
}

func TestAlarmBufferedWhileDBDown(t *testing.T) {
	w, p := newW(t)
	good := *p
	*p = filepath.Join(t.TempDir(), "missing", "x", "\x00bad.db")
	if err := w.Flush(t0); err == nil {
		t.Fatal("expected failure")
	}
	w.AddAlarm(AlarmRec{Rule: "R", Aircraft: "A", Hex: "abc123", TS: t0, Trigger: t0, Status: "gesendet", Attempt: 1})
	if _, err := newestAlarms(w, 5); err != ErrNoDB {
		t.Errorf("want ErrNoDB, got %v", err)
	}
	*p = good
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if l, err := newestAlarms(w, 5); err != nil || len(l) != 1 || l[0].Rule != "R" {
		t.Errorf("%v %v", err, l)
	}
}

func TestLegacyAlarmLogImportedOnce(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "alarmlog.ndjson")
	os.WriteFile(legacy, []byte(
		`{"time":"2026-11-22T10:00:00Z","rule":"Alt","aircraft":"DLH1","hex":"abc123","recipients":["a@b.de"],"status":"gesendet","attempt":1}`+"\n"+
			"kaputte Zeile\n"+
			`{"time":"2026-11-22T11:00:00Z","rule":"System","aircraft":"-","recipients":["a@b.de"],"status":"Fehler","attempt":1,"error":"x"}`+"\n"), 0o600)
	w, _ := newW(t)
	w.Legacy = legacy
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	l, err := newestAlarms(w, 10)
	if err != nil || len(l) != 2 || l[0].Rule != "System" || l[1].Hex != "abc123" || l[0].Error != "x" {
		t.Fatalf("%v %+v", err, l)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Error("legacy file still there")
	}
	if _, err := os.Stat(legacy + ".imported"); err != nil {
		t.Error("renamed file missing")
	}
	w.Flush(t0.Add(time.Minute))
	if n := count(t, w.db, `SELECT COUNT(*) FROM alarms`); n != 2 {
		t.Errorf("imported twice: %d", n)
	}
}

func TestMigrationV6ToV7KeepsAlarms(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v6.db")
	saved := migrations
	migrations = saved[:6]
	d, err := Open(p)
	migrations = saved
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO passes(id, hex, callsign, registration, einsatz, einsatz_grund, first_ts)
			VALUES (1, '3c6444', 'DLH1', 'D-AIXA', 'gov', 'operator', 1000)`,
		`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (1, 1000, 50, 8)`,
		`INSERT INTO alarms(pass_id, rule_name, ts, status, aircraft, hex) VALUES (1, 'mit', 2000, 'sent', 'DLH1', '3c6444')`,
		`INSERT INTO alarms(rule_name, ts, status, aircraft, hex) VALUES ('ohne', 1000, 'sent', 'ABC123', 'abc123')`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if v, _ := d.Version(); v != 6 {
		t.Fatalf("setup: version %d", v)
	}
	d.Close()
	d, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	for tbl, want := range map[string]int{"passes": 1, "positions": 1, "alarms": 2} {
		if n := count(t, d, `SELECT count(*) FROM `+tbl); n != want {
			t.Errorf("%s: %d rows", tbl, n)
		}
	}
	if n := count(t, d, `SELECT count(*) FROM alarms WHERE einsatz IS NULL AND callsign IS NULL AND registration IS NULL`); n != 2 {
		t.Errorf("old alarms must stay without the new values: %d", n)
	}
	for name, want := range map[string]int{"passes_hex": 0, "passes_hex_ts": 1} {
		if n := count(t, d, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = '`+name+`'`); n != want {
			t.Errorf("index %s: %d", name, n)
		}
	}
	w := &Writer{db: d}
	l, err := newestAlarms(w, 10)
	if err != nil || len(l) != 2 {
		t.Fatalf("%v %v", err, l)
	}
	// An old alarm takes everything from its pass; without a pass it stays empty.
	if a := l[0]; a.Callsign != "DLH1" || a.Registration != "D-AIXA" || a.Einsatz != "gov" || a.EinsatzGrund != "operator" {
		t.Errorf("old alarm with pass: %+v", a)
	}
	if a := l[1]; a.Callsign != "" || a.Registration != "" || a.Einsatz != "" || a.EinsatzGrund != "" {
		t.Errorf("old alarm without pass: %+v", a)
	}
}

// The values of the alarm come first; the pass fills a missing callsign or registration,
// but not the mission of a new alarm that had none.
func TestAlarmAircraftValues(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 30), Samples: []zone.Sample{sample(0, 900)}}})
	if err := w.Flush(t0.Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.SQL.Exec(`UPDATE passes SET callsign='PASS1', registration='D-PASS', einsatz='mil', einsatz_grund='operator'`); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(10 * time.Second)
	w.AddAlarm(AlarmRec{Rule: "own", Hex: "abc123", TS: at.Add(3 * time.Second), Trigger: at,
		Callsign: "OWN1", Registration: "D-EOWN", Einsatz: "gov?", EinsatzGrund: "helicopter"})
	w.AddAlarm(AlarmRec{Rule: "bare", Hex: "abc123", TS: at.Add(2 * time.Second), Trigger: at})
	// No pass: an alarm of another aircraft.
	w.AddAlarm(AlarmRec{Rule: "alone", Hex: "ffffff", TS: at.Add(time.Second), Trigger: at,
		Callsign: "OWN2", Registration: "D-ETWO", Einsatz: "mil", EinsatzGrund: "registration"})
	w.AddAlarm(AlarmRec{Rule: "system", Aircraft: "-", TS: at})
	if err := w.Flush(t0.Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	l, err := newestAlarms(w, 10)
	if err != nil || len(l) != 4 {
		t.Fatalf("%v %v", err, l)
	}
	for i, want := range [][4]string{
		{"OWN1", "D-EOWN", "gov?", "helicopter"},
		{"PASS1", "D-PASS", "", ""},
		{"OWN2", "D-ETWO", "mil", "registration"},
		{"", "", "", ""},
	} {
		a := l[i]
		if got := [4]string{a.Callsign, a.Registration, a.Einsatz, a.EinsatzGrund}; got != want {
			t.Errorf("%s: %q, want %q", a.Rule, got, want)
		}
	}
	if n := count(t, w.db, `SELECT count(*) FROM alarms WHERE einsatz IS NULL`); n != 0 {
		t.Errorf("new alarms must not store NULL: %d", n)
	}
	pa, err := w.db.PassAlarms(*l[0].PassID)
	if err != nil || len(pa) != 2 || pa[1].Registration != "D-EOWN" {
		t.Errorf("pass alarms: %v %+v", err, pa)
	}
}

func newestAlarms(w *Writer, n int) ([]AlarmRec, error) {
	l, _, err := w.ListAlarms(AlarmPaging{Desc: true, PerPage: n})
	return l, err
}

func TestListAlarmsPagesAndSorts(t *testing.T) {
	w, _ := newW(t)
	for i, a := range []AlarmRec{
		{Rule: "b", Callsign: "ZZZ1", Status: "sent", Attempt: 1},
		{Rule: "C", Status: "sent", Attempt: 2},
		{Rule: "a", Callsign: "aaa1", Status: "error", Error: "x"},
		{Rule: "a", Callsign: "MMM1", Status: "sent", Attempt: 1},
	} {
		a.TS = t0.Add(time.Duration(i) * time.Second)
		w.AddAlarm(a)
	}
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pg   AlarmPaging
		want string // seconds of the entries
	}{
		{AlarmPaging{Desc: true, PerPage: 3}, "3 2 1"},
		{AlarmPaging{Desc: true, PerPage: 3, Page: 1}, "0"},
		{AlarmPaging{Desc: true, PerPage: 3, Page: 2}, ""},
		{AlarmPaging{Sort: "time", PerPage: 3}, "0 1 2"},
		{AlarmPaging{Sort: "rule", PerPage: 9}, "3 2 0 1"},                 // equal ones newest first
		{AlarmPaging{Sort: "callsign", PerPage: 9}, "2 3 0 1"},             // missing last …
		{AlarmPaging{Sort: "callsign", Desc: true, PerPage: 9}, "0 3 2 1"}, // … in both directions
		{AlarmPaging{Sort: "attempt", Desc: true, PerPage: 9}, "1 3 0 2"},
	} {
		l, total, err := w.ListAlarms(c.pg)
		var got []string
		for _, a := range l {
			got = append(got, fmt.Sprint(int(a.TS.Sub(t0).Seconds())))
		}
		if err != nil || total != 4 || strings.Join(got, " ") != c.want {
			t.Errorf("%+v: %v of %d, %v; want %s", c.pg, got, total, err, c.want)
		}
	}
	for s := range alarmSorts {
		if _, _, err := w.ListAlarms(AlarmPaging{Sort: s, PerPage: 1}); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
}
