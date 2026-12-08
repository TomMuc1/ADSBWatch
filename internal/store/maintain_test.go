package store

import (
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

func TestMaintDue(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	at := func(d string) time.Time { x, _ := time.ParseInLocation("2006-01-02 15:04", d, loc); return x }
	cases := []struct {
		now, last string
		want      bool
	}{
		{"2026-11-23 03:29", "2026-11-22 03:31", false}, // too early
		{"2026-11-23 03:30", "2026-11-22 03:31", true},
		{"2026-11-23 14:00", "2026-11-22 03:31", true},  // missed the night (service was off): run when up
		{"2026-11-23 03:45", "2026-11-23 03:30", false}, // already ran today
		{"2026-11-24 03:30", "2026-11-23 03:30", true},
	}
	for _, c := range cases {
		if got := MaintDue(at(c.now), at(c.last), loc); got != c.want {
			t.Errorf("%s / %s: %v want %v", c.now, c.last, got, c.want)
		}
	}
	// A restart before 03:30 keeps tonight's run, a restart after it waits for tomorrow.
	if !MaintDue(at("2026-11-23 03:40"), MaintInitial(at("2026-11-23 02:00"), loc), loc) || MaintDue(at("2026-11-23 15:00"), MaintInitial(at("2026-11-23 14:00"), loc), loc) {
		t.Error("MaintInitial")
	}
	if MaintDue(at("2026-11-23 12:00"), time.Time{}, loc) {
		t.Error("unknown last run must not trigger")
	}
}

func TestMaintainRetentionOptimizeVacuum(t *testing.T) {
	w, _ := newW(t)
	if _, err := w.Maintain(t0, 1); err != ErrNoDB {
		t.Fatalf("without db: %v", err)
	}
	w.Flush(t0)
	now := t0.Add(100 * 24 * time.Hour)
	old, recent := t0.UnixMilli(), now.Add(-time.Hour).UnixMilli()
	w.db.SQL.Exec(`INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (1, 'a', ?, ?), (2, 'b', ?, ?)`, old, old, recent, recent)
	tx, _ := w.db.SQL.Begin()
	for i := 0; i < 45000; i++ { // more than two delete chunks, enough pages to trigger VACUUM
		tx.Exec(`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (1, ?, 50, 8)`, old+int64(i))
	}
	tx.Exec(`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (2, ?, 50, 8)`, recent)
	tx.Commit()
	// retention 0 = keep everything
	if r, err := w.Maintain(now, 0); err != nil || r.DeletedPositions != 0 || r.Vacuumed {
		t.Fatalf("keep all: %+v %v", r, err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM positions`); n != 45001 {
		t.Fatalf("rows %d", n)
	}
	r, err := w.Maintain(now, 2)
	if err != nil || r.DeletedPositions != 45000 || !r.Vacuumed || r.FreePercent < 20 {
		t.Fatalf("retention: %+v %v", r, err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM positions`); n != 1 {
		t.Errorf("recent position must stay: %d", n)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 2 {
		t.Errorf("passes are kept forever: %d", n)
	}
	// Vacuum at most monthly: a second run soon after does not repeat it.
	if r2, err := w.Maintain(now.Add(24*time.Hour), 2); err != nil || r2.Vacuumed {
		t.Errorf("second run: %+v %v", r2, err)
	}
	// The vacuum and the maintenance summaries are queued as system events and written to
	// metrics.db by the next flush.
	if err := w.Flush(now.Add(48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	var msg string
	w.mdb.SQL.QueryRow(`SELECT message FROM events WHERE message LIKE '{"k":"event.vacuumed"%'`).Scan(&msg)
	if !strings.Contains(i18n.Unpack("de", msg), "Datenbank verkleinert (") || !strings.Contains(i18n.Unpack("en", msg), "% free)") {
		t.Errorf("vacuum event: %q", msg)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '{"k":"event.maintenance%'`); n != 3 {
		t.Errorf("maintenance events: %d", n)
	}
}

// 03:30 is that of the zone given: 22:00 UTC the day before in Kolkata.
func TestMaintDueFollowsZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	last := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	if MaintDue(time.Date(2026, 11, 17, 21, 59, 0, 0, time.UTC), last, loc) {
		t.Error("due before 03:30")
	}
	if !MaintDue(time.Date(2026, 11, 17, 22, 0, 0, 0, time.UTC), last, loc) {
		t.Error("not due at 03:30")
	}
}
