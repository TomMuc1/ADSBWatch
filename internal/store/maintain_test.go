package store

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

func TestMaintDue(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	at := func(d string) time.Time {
		if d == "" {
			return time.UnixMilli(0)
		}
		x, err := time.ParseInLocation("2006-01-02 15:04", d, loc)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	const long = "2026-11-01 12:00"
	cases := []struct {
		now, last, started string
		want               bool
	}{
		{"2026-11-23 03:29", "2026-11-22 03:31", long, false}, // too early
		{"2026-11-23 03:30", "2026-11-22 03:31", long, true},
		{"2026-11-23 05:00", "2026-11-22 03:31", long, true},  // the database was not reachable before
		{"2026-11-23 03:45", "2026-11-23 03:30", long, false}, // already ran today
		{"2026-11-24 03:30", "2026-11-23 14:00", long, true},  // made up for during the day: the night runs, too
		{"2026-11-23 03:30", "", "2026-11-23 03:00", true},
		// Started after 03:30.
		{"2026-11-23 14:59", "2026-11-22 03:30", "2026-11-23 14:00", false},
		{"2026-11-23 15:00", "2026-11-22 03:30", "2026-11-23 14:00", true},
		{"2026-11-23 15:00", "", "2026-11-23 14:00", true},
		{"2026-11-23 15:00", "2026-11-23 03:30", "2026-11-23 14:00", false}, // ran before the restart
		{"2026-11-23 15:00", "2026-11-22 20:00", "2026-11-23 14:00", false}, // less than 24 h ago
		{"2026-11-23 20:01", "2026-11-22 20:00", "2026-11-23 14:00", true},
		{"2026-11-23 15:00", "2027-11-23 03:30", "2026-11-23 14:00", true}, // the clock was wrong
	}
	for _, c := range cases {
		if got := MaintDue(at(c.now), at(c.last), at(c.started), loc); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	for _, c := range [][2]string{{"2026-11-23 03:29", "2026-11-23 03:30"}, {"2026-11-23 03:30", "2026-11-24 03:30"},
		{"2026-10-24 12:00", "2026-10-25 03:30"}, {"2026-11-30 23:59", "2026-12-01 03:30"}} {
		if got := NextMaint(at(c[0]), loc); !got.Equal(at(c[1])) {
			t.Errorf("after %s: %v", c[0], got)
		}
	}
}

// 60 days, one minute after the other: a Raspberry Pi that is on only in the daytime has a run every day, one that is
// always on one every night, however often its service is started again.
func TestMaintSixtyDays(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	begin := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	for name, c := range map[string]struct {
		on       func(h int) bool
		restarts bool
	}{
		"off at night":      {func(h int) bool { return h >= 8 && h < 22 }, false},
		"always on":         {func(h int) bool { return true }, false},
		"started every 2 h": {func(h int) bool { return true }, true},
	} {
		last, started := time.UnixMilli(0), time.Time{}
		runs := map[string]int{}
		for now := begin; now.Before(begin.AddDate(0, 0, 60)); now = now.Add(time.Minute) {
			if !c.on(now.Hour()) || c.restarts && now.Hour()%2 == 0 && now.Minute() == 0 {
				started = time.Time{}
				continue
			}
			if started.IsZero() {
				started = now
			}
			if MaintDue(now, last, started, loc) {
				last = now
				runs[now.Format("01-02")]++
			}
		}
		if len(runs) != 60 {
			t.Errorf("%s: runs on %d of 60 days", name, len(runs))
		}
		for day, n := range runs {
			if n > 1 && day != "10-01" { // the first run ever does not wait for the night
				t.Errorf("%s: %d runs on %s", name, n, day)
			}
		}
	}
}

func TestMaintainOptimizeVacuum(t *testing.T) {
	w, _ := newW(t)
	if _, err := w.Maintain(t0); err != ErrNoDB {
		t.Fatalf("without db: %v", err)
	}
	w.Flush(t0)
	now := t0.Add(100 * 24 * time.Hour)
	// 1200 overflights, the 200 oldest with 225 positions each (enough pages to trigger VACUUM),
	// the others with one.
	tx, _ := w.db.SQL.Begin()
	for id := 1; id <= 1200; id++ {
		ts := t0.UnixMilli() + int64(id)*1000
		tx.Exec(`INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (?, 'a', ?, ?)`, id, ts, ts)
		n := 1
		if id <= 200 {
			n = 225
		}
		putTrack(t, tx, int64(id), ts, n)
	}
	tx.Commit()
	if r, err := w.Maintain(now); err != nil || r.Vacuumed {
		t.Fatalf("nothing free: %+v %v", r, err)
	}
	exec(t, w.db, `DELETE FROM passes WHERE id <= 200`)
	r, err := w.Maintain(now)
	if err != nil || !r.Vacuumed || r.FreePercent < 20 {
		t.Fatalf("a part free: %+v %v", r, err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1000 || positions(t, w.db) != 1000 {
		t.Errorf("%d passes, %d positions", n, positions(t, w.db))
	}
	// Vacuum at most monthly: a second run soon after does not repeat it.
	if r2, err := w.Maintain(now.Add(24 * time.Hour)); err != nil || r2.Vacuumed {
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
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '{"k":"event.maintained%'`); n != 3 {
		t.Errorf("maintenance events: %d", n)
	}
	var ev string
	w.mdb.SQL.QueryRow(`SELECT message FROM events WHERE message LIKE '{"k":"event.maintained_vacuum"%'`).Scan(&ev)
	if !strings.Contains(i18n.Unpack("en", ev), "database compacted") {
		t.Errorf("maintenance event: %q", ev)
	}
}

// 03:30 is that of the zone given: 22:00 UTC the day before in Kolkata.
func TestMaintDueFollowsZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	last := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	if MaintDue(time.Date(2026, 11, 17, 21, 59, 0, 0, time.UTC), last, last, loc) {
		t.Error("due before 03:30")
	}
	if !MaintDue(time.Date(2026, 11, 17, 22, 0, 0, 0, time.UTC), last, last, loc) {
		t.Error("not due at 03:30")
	}
}

// bigTracks fills the overflight database with the room of n positions so that copying or
// vacuuming it takes a noticeable time.
func bigTracks(t *testing.T, w *Writer, n int) {
	t.Helper()
	w.db.SQL.Exec(`INSERT OR IGNORE INTO passes(id, hex, first_ts, last_ts) VALUES (1, 'a', 1, 1)`)
	tx, _ := w.db.SQL.Begin()
	for i := 0; i < n; i += 100 {
		tx.Exec(`INSERT INTO tracks(pass_id, ts, data) VALUES (1, ?, randomblob(4000))`, i)
	}
	tx.Commit()
}

// addWhile calls Add while run is working and reports how many calls both started and ended
// before run finished: they did not wait for it.
func addWhile(t *testing.T, w *Writer, run func()) int {
	t.Helper()
	var finished atomic.Bool
	done := make(chan struct{})
	go func() { run(); finished.Store(true); close(done) }()
	n := 0
	for i := 1; !finished.Load(); i++ {
		fast(t, "Add", func() { addPass(w, uint64(100+i), "abc100") })
		if !finished.Load() {
			n++
		}
	}
	<-done
	return n
}

// A running backup or maintenance does not stop Add from taking events.
func TestCopyAndMaintainDoNotBlockAdd(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	bigTracks(t, w, 400000)
	dst := filepath.Join(t.TempDir(), "copy.db")
	var cerr error
	if n := addWhile(t, w, func() { cerr = w.CopyTo(context.Background(), dst, t0) }); n == 0 || cerr != nil {
		t.Errorf("CopyTo: %d Add calls during the copy, error %v", n, cerr)
	}
	w.db.SQL.Exec(`DELETE FROM tracks`)
	now := t0.Add(100 * 24 * time.Hour)
	var res MaintResult
	var merr error
	if n := addWhile(t, w, func() { res, merr = w.Maintain(now) }); n == 0 || merr != nil || !res.Vacuumed {
		t.Errorf("Maintain: %d Add calls during the run, %+v %v", n, res, merr)
	}
}

// The time of the last VACUUM is kept in meta of the file itself.
func TestVacuumTimeInMeta(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	bigTracks(t, w, 45000)
	w.db.SQL.Exec(`DELETE FROM tracks`)
	now := t0.Add(100 * 24 * time.Hour)
	if r, err := w.Maintain(now); err != nil || !r.Vacuumed {
		t.Fatalf("first: %+v %v", r, err)
	}
	var v string
	if err := w.db.SQL.QueryRow(`SELECT value FROM meta WHERE key = 'last_vacuum'`).Scan(&v); err != nil || v != strconv.FormatInt(now.UnixMilli(), 10) {
		t.Fatalf("meta: %q %v", v, err)
	}
	bigTracks(t, w, 45000)
	w.db.SQL.Exec(`DELETE FROM tracks`)
	if r, _ := w.Maintain(now.Add(24 * time.Hour)); r.Vacuumed {
		t.Error("vacuumed again within a month")
	}
	w.recalcWG.Wait()
	w.db.packing.Store(true) // tracks are being packed: it would be too early, and the next one a month away
	if r, _ := w.Maintain(now.Add(31 * 24 * time.Hour)); r.Vacuumed {
		t.Error("vacuumed while tracks are being packed")
	}
	w.db.packing.Store(false)
	if r, _ := w.Maintain(now.Add(31 * 24 * time.Hour)); !r.Vacuumed {
		t.Error("no vacuum after a month")
	}
}

// VACUUM needs room for a copy in the folder for temporary files and one next to the database, on one disk both.
func TestVacuumRoom(t *testing.T) {
	d := statDB(t)
	pages, free, size, err := filePages(d)
	if err != nil {
		t.Fatal(err)
	}
	need := uint64((pages - free) * size)
	oldFree, oldTemp, oldSame := freeBytes, tempDir, sameDisk
	defer func() { freeBytes, tempDir, sameDisk = oldFree, oldTemp, oldSame }()
	tempDir = func() string { return "/temp" }
	for _, c := range []struct {
		same       bool
		data, temp uint64
		want       bool
	}{{true, 2 * need, 0, true}, {true, 2*need - 1, 0, false}, {false, need, need, true}, {false, need - 1, need, false}, {false, 100 * need, need - 1, false}} {
		sameDisk = func(a, b string) bool { return c.same }
		freeBytes = func(dir string) (uint64, error) {
			if dir == "/temp" {
				return c.temp, nil
			}
			return c.data, nil
		}
		if ok, err := vacuumRoom(d); ok != c.want || err != nil {
			t.Errorf("%+v: %v %v", c, ok, err)
		}
	}
}

// What is recorded after waiting for the maintenance has the time at which it happened.
func TestEventTimeAfterWaiting(t *testing.T) {
	w, _ := newW(t)
	w.io.Lock()
	done := make(chan error)
	go func() { done <- w.Flush(t0) }()
	time.Sleep(1200 * time.Millisecond)
	w.io.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '%event.db_opened%' AND ts >= `+strconv.FormatInt(t0.UnixMilli()+1000, 10)); n != 1 {
		t.Error("the event has the time at which the waiting began")
	}
}

// Compacting leaves no log as large as the database behind: the free space would seem to be short.
func TestVacuumEmptiesTheLog(t *testing.T) {
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.SQL.Exec(`CREATE TABLE big AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) SELECT randomblob(1000) AS b FROM n`); err != nil {
		t.Fatal(err)
	}
	if done, err := w.db.vacuum(); err != nil || !done || Compacting() {
		t.Fatalf("done %v, %v, still compacting %v", done, err, Compacting())
	}
	if st, err := os.Stat(*p + "-wal"); err != nil || st.Size() != 0 {
		t.Errorf("log: %v, %v", st, err)
	}
	w.Close(t0)
}
