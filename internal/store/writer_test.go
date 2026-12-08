package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/geo"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/zone"
)

var t0 = time.Unix(1_700_000_000, 0)

func sample(sec int, dist float64) zone.Sample {
	h := 500.0 + float64(sec)
	g := 90.0
	ft := 1900.0
	return zone.Sample{TS: t0.Add(time.Duration(sec) * time.Second), Lat: 50.01, Lon: 8.0, AltGeomFt: &ft, HeightM: &h,
		HeightSrc: geo.SourceGPS, DistM: dist, GSKt: &g, Squawk: "1000", Src: "adsb"}
}

func pass(key uint64, hex string, n int) zone.Pass {
	min, max := 500.0, 510.0
	return zone.Pass{Key: key, Hex: hex, Callsign: "DLH1", ZoneEnterTS: t0, FirstTS: t0, LastTS: t0.Add(time.Duration(n) * time.Second),
		MinDistM: 100, MinHeightM: &min, MaxHeightM: &max, Squawks: []string{"1000", "7700"}, Emergency: true, PositionCount: n}
}

func count(t *testing.T, d *DB, q string) int {
	var n int
	if err := d.SQL.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// evCount writes the queued system events to metrics.db and counts those whose message is
// LIKE pattern there.
func evCount(t *testing.T, w *Writer, pattern string) int {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mdb == nil {
		t.Fatal("metrics.db not open")
	}
	if err := w.writeMetrics(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := w.mdb.SQL.QueryRow(`SELECT count(*) FROM events WHERE message LIKE ?`, pattern).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func newW(t *testing.T) (*Writer, *string) {
	path := filepath.Join(t.TempDir(), "w.db")
	p := &path
	w := NewWriter(func() string { return *p })
	t.Cleanup(w.recalcWG.Wait) // runs before the temp dir is removed
	return w, p
}

func TestWriterStoresPassAndPositions(t *testing.T) {
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 3), Samples: []zone.Sample{sample(2, 700), sample(2, 700)}}}) // duplicate ts ignored
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: func() zone.Pass {
		q := pass(1, "abc123", 3)
		q.Closed, q.ZoneLeaveTS = true, t0.Add(3*time.Second)
		return q
	}()}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	w.db.SQL.Exec(`UPDATE passes SET alarm_sent=1`)
	db := w.db
	if count(t, db, `SELECT count(*) FROM passes`) != 1 || count(t, db, `SELECT count(*) FROM positions`) != 3 {
		t.Fatal("row counts")
	}
	var hex, cs, sq string
	var enter, leave, first, last int64
	var em, pc int
	var mind, minh float64
	if err := db.SQL.QueryRow(`SELECT hex, callsign, squawks, zone_enter_ts, zone_leave_ts, first_ts, last_ts, emergency, position_count, min_dist_m, min_height_m FROM passes`).
		Scan(&hex, &cs, &sq, &enter, &leave, &first, &last, &em, &pc, &mind, &minh); err != nil {
		t.Fatal(err)
	}
	if hex != "abc123" || cs != "DLH1" || sq != "1000,7700" || enter != t0.UnixMilli() || leave != t0.Add(3*time.Second).UnixMilli() ||
		last != t0.Add(3*time.Second).UnixMilli() || em != 1 || pc != 3 || mind != 100 || minh != 500 {
		t.Fatalf("pass row: %s %s %s %d %d %d %d %d %d", hex, cs, sq, enter, leave, first, last, em, pc)
	}
	var src, hs string
	var ft int
	var dist float64
	if err := db.SQL.QueryRow(`SELECT src, height_src, alt_geom_ft, dist_m FROM positions WHERE ts=?`, t0.UnixMilli()).Scan(&src, &hs, &ft, &dist); err != nil ||
		src != "adsb" || hs != "gps" || ft != 1900 || dist != 900 {
		t.Fatalf("position row: %v %s %s %d %v", err, src, hs, ft, dist)
	}
	if count(t, w.mdb, `SELECT count(*) FROM events WHERE message LIKE '{"k":"event.db_opened"%'`) != 1 {
		t.Fatal("open event missing")
	}
	// a later update must not reset alarm_sent
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 4), Samples: []zone.Sample{sample(4, 600)}}})
	if err := w.Flush(t0.Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if count(t, db, `SELECT alarm_sent FROM passes`) != 1 || count(t, db, `SELECT count(*) FROM passes`) != 1 {
		t.Fatal("update must update the same row and keep alarm_sent")
	}
	_ = p
	if st := w.Status(); !st.OK || st.Buffered != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestWriterBuffersWhileDatabaseMissingThenCatchesUp(t *testing.T) {
	dir := t.TempDir()
	bad := "/dev/null/nope/a.db" // parent is not a directory → cannot be created
	good := filepath.Join(dir, "g.db")
	cur := bad
	w := NewWriter(func() string { return cur })
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "a", 2), Samples: []zone.Sample{sample(0, 1), sample(1, 1)}}})
	if err := w.Flush(t0); err == nil {
		t.Fatal("expected failure")
	}
	st := w.Status()
	if st.OK || !strings.HasPrefix(i18n.Unpack("en", st.Error), "a.db: ") || st.Buffered != 2 || !st.Failing {
		t.Fatalf("%+v", st)
	}
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "a", 3), Samples: []zone.Sample{sample(2, 1)}}})
	// drive is "mounted" again, but no retry before 30 s have passed
	cur = good
	if err := w.Flush(t0.Add(10 * time.Second)); err == nil {
		t.Fatal("must not retry within 30 s")
	}
	if w.Status().Buffered != 3 {
		t.Fatal("buffer lost")
	}
	if err := w.Flush(t0.Add(31 * time.Second)); err != nil {
		t.Fatal(err)
	}
	db := w.db
	if count(t, db, `SELECT count(*) FROM positions`) != 3 || count(t, db, `SELECT count(*) FROM passes`) != 1 {
		t.Fatal("catch-up incomplete")
	}
	if count(t, w.mdb, `SELECT count(*) FROM events WHERE level='error' AND message LIKE '{"k":"event.db_unreachable"%'`) != 1 ||
		count(t, w.mdb, `SELECT count(*) FROM events WHERE message = '{"k":"event.db_back","a":{"n":"3"}}'`) != 1 {
		t.Fatal("system events missing")
	}
	if st := w.Status(); !st.OK || st.Buffered != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestWriterRecoversWhenConnectionBreaksMidRun(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	w.db.SQL.Close() // simulate a vanished volume: every statement now fails
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "a", 1), Samples: []zone.Sample{sample(0, 1)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err == nil {
		t.Fatal("expected failure")
	}
	if st := w.Status(); st.OK || st.Buffered != 1 {
		t.Fatalf("%+v", st)
	}
	if err := w.Flush(t0.Add(40 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if count(t, w.db, `SELECT count(*) FROM positions`) != 1 {
		t.Fatal("not written after reconnect")
	}
}

func TestWriterDropsOldestWhenBufferFull(t *testing.T) {
	cur := "/dev/null/nope/a.db"
	w := NewWriter(func() string { return cur })
	mk := func(key uint64, n int) zone.Event {
		var ss []zone.Sample
		for i := 0; i < n; i++ {
			ss = append(ss, sample(i, 1))
		}
		return zone.Event{Kind: zone.Started, Pass: pass(key, "a", n), Samples: ss}
	}
	w.Add([]zone.Event{mk(1, 30000)})
	w.Add([]zone.Event{mk(2, 30000)}) // exceeds 50 000 → oldest event dropped
	st := w.Status()
	if st.Buffered != 30000 || st.Dropped != 30000 {
		t.Fatalf("%+v", st)
	}
	cur = filepath.Join(t.TempDir(), "g.db")
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if count(t, w.mdb, `SELECT count(*) FROM events WHERE level='warn' AND message = '{"k":"event.buffer_full","a":{"n":"30000"}}'`) != 1 {
		t.Fatal("drop not logged")
	}
}

func TestWriterPathChangeSwitchesWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	cur := a
	w := NewWriter(func() string { return cur })
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "a", 1), Samples: []zone.Sample{sample(0, 1)}}})
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "a", 2), Samples: []zone.Sample{sample(1, 1)}}})
	cur = b
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "a", 3), Samples: []zone.Sample{sample(2, 1)}}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if st := w.Status(); st.Path != b {
		t.Fatalf("%+v", st)
	}
	// pending data went to the old database, new data (same pass key) created a row in the new one
	da, _ := Open(a)
	defer da.Close()
	if count(t, da, `SELECT count(*) FROM positions`) != 2 {
		t.Fatal("old database incomplete")
	}
	if count(t, w.db, `SELECT count(*) FROM positions`) != 1 || count(t, w.db, `SELECT count(*) FROM passes`) != 1 {
		t.Fatal("new database incomplete")
	}
	if !strings.HasSuffix(w.db.Path, "b.db") {
		t.Fatal(w.db.Path)
	}
}

func TestWriterClosesPassesLeftOpenByCrashedRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	d, _ := Open(path)
	d.SQL.Exec(`INSERT INTO passes(hex, first_ts, last_ts, zone_leave_ts) VALUES ('x', 1000, 5000, NULL)`)
	d.Close()
	w := NewWriter(func() string { return path })
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if count(t, w.db, `SELECT count(*) FROM passes WHERE zone_leave_ts = 5000`) != 1 {
		t.Fatal("open pass not closed")
	}
}

func TestWriterCloseFlushes(t *testing.T) {
	w, p := newW(t)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "a", 1), Samples: []zone.Sample{sample(0, 1)}}})
	if err := w.Close(t0); err != nil {
		t.Fatal(err)
	}
	d, err := Open(*p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if count(t, d, `SELECT count(*) FROM positions`) != 1 {
		t.Fatal("not flushed on close")
	}
}

func TestWriterEnrichFillsAircraftColumnsAndKeepsThem(t *testing.T) {
	w, _ := newW(t)
	known := false
	w.Enrich = func(hex string) (string, string, string, string, string) {
		if !known {
			return "", "", "", "", ""
		}
		return "", "A320", "L2J", "", ""
	}
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(0, 900)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	q := func() (string, string) {
		var typ, desc string
		w.db.SQL.QueryRow(`SELECT COALESCE(type_code,''), COALESCE(type_desc,'') FROM passes`).Scan(&typ, &desc)
		return typ, desc
	}
	if typ, _ := q(); typ != "" {
		t.Fatalf("not known yet, got %q", typ)
	}
	known = true // looked up while the pass is still open: filled in at the next write
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(1, 800)}}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if typ, desc := q(); typ != "A320" || desc != "L2J" {
		t.Fatalf("%q %q", typ, desc)
	}
	known = false // a later empty answer never erases the stored snapshot
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 3), Samples: []zone.Sample{sample(2, 700)}}})
	if err := w.Flush(t0.Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if typ, _ := q(); typ != "A320" {
		t.Fatalf("erased: %q", typ)
	}
}

// The last attempt on shutdown ignores the pause after a failure.
func TestCloseTriesOnceMore(t *testing.T) {
	w, p := newW(t)
	good := *p
	*p = filepath.Join(good, "x.db") // a file is in the way
	if err := os.WriteFile(good, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if w.Flush(t0) == nil {
		t.Fatal("no error")
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(0, 900)}}})
	*p = good
	if err := w.Close(t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	d, err := Open(good)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Errorf("%d passes", n)
	}
}
