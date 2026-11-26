package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func TestAlarmLinkedToPass(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "ABC123", 30), Samples: []zone.Sample{sample(0, 900)}}})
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
	list, err := w.ListAlarms(10)
	if err != nil || len(list) != 4 {
		t.Fatalf("%v %v", err, list)
	}
	// newest first: gesendet attempt 2 (45 s)
	if list[0].Status != "gesendet" || list[0].Attempt != 2 || list[0].PassID == nil {
		t.Errorf("newest: %+v", list[0])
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
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "ABC123", 40)}})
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
	if _, err := w.ListAlarms(5); err != ErrNoDB {
		t.Errorf("want ErrNoDB, got %v", err)
	}
	*p = good
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if l, err := w.ListAlarms(5); err != nil || len(l) != 1 || l[0].Rule != "R" {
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
	l, err := w.ListAlarms(10)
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
