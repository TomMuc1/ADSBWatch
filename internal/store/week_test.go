package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestFigures(t *testing.T) {
	d := statDB(t)
	statPass(t, d, "aaaaaa", "2026-11-22 23:59")                       // before
	a := statPass(t, d, "aaaaaa", "2026-11-23 00:00", "einsatz='mil'") // first of the week
	statPass(t, d, "aaaaaa", "2026-11-25 12:00", "einsatz='mil?'")
	statPass(t, d, "bbbbbb", "2026-11-26 12:00", "einsatz='gov'")
	statPass(t, d, "cccccc", "2026-11-27 12:00", "einsatz='gov?'")
	statPass(t, d, "dddddd", "2026-11-29 23:59")
	statPass(t, d, "eeeeee", "2026-11-30 00:00")             // after
	statAlarm(t, d, "x", "aaaaaa", "2026-11-23 00:00", 2, a) // two attempts count once
	statAlarm(t, d, "x", "zzzzzz", "2026-11-28 08:00", 1, 0) // no pass: counts
	statAlarm(t, d, "x", "aaaaaa", "2026-11-22 23:59", 1, 0) // before
	statAlarm(t, d, "x", "aaaaaa", "2026-11-30 00:00", 1, 0) // after
	if _, err := d.SQL.Exec(`INSERT INTO alarms(rule_name, ts, attempt) VALUES ('summary', ?, 0)`, at("2026-11-25 12:00").UnixMilli()); err != nil {
		t.Fatal(err) // a summary mail has no trigger and is no alarm
	}
	got, err := d.Figures(at("2026-11-23 00:00"), at("2026-11-30 00:00"))
	if want := (Figures{Passes: 5, Aircraft: 4, Mil: 2, Gov: 2, Alarms: 2}); err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := d.Figures(at("2026-01-01 00:00"), at("2026-01-08 00:00")); err != nil || got != (Figures{}) {
		t.Fatalf("empty week %+v %v", got, err)
	}
}

func TestHasAlarm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	w := NewWriter(func() string { return path })
	since := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	if _, err := w.HasAlarm("summary", since); err != ErrNoDB {
		t.Fatalf("without database: %v", err)
	}
	if err := w.Flush(since); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(since) })
	has := func() bool {
		t.Helper()
		ok, err := w.HasAlarm("summary", since)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	w.AddAlarm(AlarmRec{Rule: "summary", TS: since.Add(-time.Hour), Status: "sent"})
	w.AddAlarm(AlarmRec{Rule: "system", TS: since.Add(time.Hour), Status: "sent"})
	w.AddAlarm(AlarmRec{Rule: "summary", Hex: "3c6444", TS: since.Add(time.Hour), Status: "sent"}) // an alert rule of that name
	w.AddAlarm(AlarmRec{Rule: "summary", TS: since.Add(time.Hour), Status: "error"})
	w.AddAlarm(AlarmRec{Rule: "summary", TS: since.Add(time.Hour), Status: "gave_up"})
	if has() {
		t.Fatal("older or other entries counted")
	}
	if err := w.Flush(since.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if has() {
		t.Fatal("older or other entries counted in the database")
	}
	w.AddAlarm(AlarmRec{Rule: "summary", TS: since.Add(time.Hour), Status: "mail_off"})
	if !has() {
		t.Fatal("entry not found")
	}
}
