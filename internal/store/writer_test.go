package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/figures"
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
	w.io.Lock()
	defer w.io.Unlock()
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
		q.Closed, q.ZoneLeaveTS, q.ZoneInside = true, t0.Add(3*time.Second), 2500*time.Millisecond
		return q
	}()}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if count(t, w.db, `SELECT count(*) FROM passes WHERE zone_inside_ms = 2500`) != 1 {
		t.Fatal("zone_inside_ms not written")
	}
	w.db.SQL.Exec(`UPDATE passes SET alarm_sent=1`)
	db := w.db
	if count(t, db, `SELECT count(*) FROM passes`) != 1 || positions(t, db) != 3 {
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
	if tr, err := db.PassTrack(1); err != nil || tr[0].TS != t0.UnixMilli() || tr[0].Src != "adsb" || tr[0].HeightSrc != "gps" ||
		*tr[0].AltGeomFt != 1900 || *tr[0].DistM != 900 {
		t.Fatalf("position: %v %+v", err, tr[0])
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
	if positions(t, db) != 3 || count(t, db, `SELECT count(*) FROM passes`) != 1 {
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
	if positions(t, w.db) != 1 {
		t.Fatal("not written after reconnect")
	}
}

// After a failure the database may be another one by the time writing works again: the row ids of the old
// file must not hit an overflight of the new one.
func TestWriterPathChangeAfterFailure(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	cur := b
	path := func() string { return cur }
	o := NewWriter(path)
	o.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "old", 1), Samples: []zone.Sample{sample(0, 1)}}})
	if err := o.Flush(t0); err != nil {
		t.Fatal(err)
	}
	o.recalcWG.Wait()
	o.Close(t0)

	cur = a
	w := NewWriter(path)
	t.Cleanup(func() { w.recalcWG.Wait(); w.Close(t0.Add(2 * time.Minute)) })
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "new", 1), Samples: []zone.Sample{sample(10, 1)}}})
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.db.SQL.Close() // the database fails
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "new", 2), Samples: []zone.Sample{sample(11, 1)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err == nil {
		t.Fatal("expected failure")
	}
	cur = b
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM passes`); n != 2 {
		t.Errorf("%d overflights, want 2", n)
	}
	for hex, want := range map[string]int{"old": 1, "new": 2} {
		if n := count(t, w.db, `SELECT coalesce(max(position_count), 0) FROM passes WHERE hex = '`+hex+`'`); n != want {
			t.Errorf("%s: position_count %d, want %d", hex, n, want)
		}
	}
	tr, err := w.db.PassTrack(1)
	if err != nil || len(tr) != 1 || tr[0].TS != t0.UnixMilli() {
		t.Errorf("track of the old overflight: %v %v", tr, err)
	}
}

// When the buffer is full the oldest positions go; the overflights they belong to stay.
func TestWriterDropsOldestWhenBufferFull(t *testing.T) {
	cur := "/dev/null/nope/a.db"
	w := NewWriter(func() string { return cur })
	defer func() { w.Close(t0) }()
	w.MaxBuffered = 5000
	start, end := map[uint64]int{1: 0, 2: 1000}, 4000 // two flights, a position every second
	for sec := 0; sec < end; sec++ {
		for key, from := range start {
			if sec >= from {
				w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(key, fmt.Sprintf("abc00%d", key), sec), Samples: []zone.Sample{sample(sec, 1)}}})
			}
		}
		if w.weight > w.MaxBuffered {
			t.Fatalf("%d waiting after %d s", w.weight, sec)
		}
	}
	st := w.Status()
	if all := end + end - 1000; int64(st.Buffered)+st.Dropped != int64(all) || st.Buffered < 4500 {
		t.Fatalf("%+v of %d", st, all)
	}
	cur = filepath.Join(t.TempDir(), "g.db")
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := positions(t, w.db); n != st.Buffered {
		t.Errorf("%d positions stored, %d were waiting", n, st.Buffered)
	}
	var first [3]int64
	for id := int64(1); id <= 2; id++ {
		p, err := w.db.PassTrack(id)
		if err != nil || len(p) == 0 || p[len(p)-1].TS != t0.Add(time.Duration(end-1)*time.Second).UnixMilli() {
			t.Fatalf("overflight %d: %d positions, the newest must be there (%v)", id, len(p), err)
		}
		first[id] = p[0].TS
	}
	if d := first[1] - first[2]; d < -60000 || d > 60000 {
		t.Errorf("the oldest did not go first: %v", first)
	}
	if count(t, w.mdb, fmt.Sprintf(`SELECT count(*) FROM events WHERE level='warn' AND message = '{"k":"event.buffer_full","a":{"n":"%d"}}'`, st.Dropped)) != 1 {
		t.Fatal("drop not logged")
	}
}

// 300 aircraft in the zone while the database is away for 5 hours: every second a new state of each overflight,
// every 30 s a position. That must fit into the memory of a small Pi, and nothing may be missing afterwards.
func TestLongOutage(t *testing.T) {
	cur := "/dev/null/nope/a.db"
	w := NewWriter(func() string { return cur })
	defer func() { w.Close(t0) }()
	w.MaxBuffered = 400000 // as with 1 GB
	w.FlushEvery, w.EarlyFlushAt, w.EarlyFlushGap = time.Hour, 100000, time.Minute
	const aircraft, seconds, flight = 300, 5 * 3600, 3600
	w.Flush(t0)
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before, added := heap(), 0
	evs := make([]zone.Event, 0, aircraft)
	for sec := 0; sec < seconds; sec++ {
		evs = evs[:0]
		for i := 0; i < aircraft; i++ {
			since := (sec + i*7) % flight // of a flight of one hour
			e := zone.Event{Kind: zone.Updated, Pass: pass(uint64((sec+i*7)/flight*aircraft+i+1), fmt.Sprintf("%06x", i), sec)}
			if since == flight-1 {
				e.Kind = zone.Closed
			}
			if since%30 == 0 {
				e.Samples = []zone.Sample{sample(sec, 1)}
				added++
			}
			evs = append(evs, e)
		}
		w.Add(evs)
		if sec == 3600 && w.weight >= w.EarlyFlushAt {
			t.Error("after an hour so much waits that it is written early")
		}
		if sec%1000 == 0 {
			if n := w.Status().Buffered; n != added {
				t.Fatalf("%d waiting, %d were added", n, added)
			}
		}
	}
	used := heap() - before
	t.Logf("%d positions of %d overflights: %d MB", added, len(w.queue), used>>20)
	if used > 100<<20 {
		t.Errorf("%d MB", used>>20)
	}
	flights := len(w.queue)
	cur = filepath.Join(t.TempDir(), "g.db")
	if err := w.Flush(t0.Add(seconds * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, p := positions(t, w.db), count(t, w.db, `SELECT count(*) FROM passes`); n != added || p != flights || w.Status().Dropped != 0 {
		t.Errorf("%d positions of %d overflights stored, want %d of %d", n, p, added, flights)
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
	if positions(t, da) != 2 {
		t.Fatal("old database incomplete")
	}
	if positions(t, w.db) != 1 || count(t, w.db, `SELECT count(*) FROM passes`) != 1 {
		t.Fatal("new database incomplete")
	}
	if !strings.HasSuffix(w.db.Path, "b.db") {
		t.Fatal(w.db.Path)
	}
}

func TestWriterClosesPassesLeftOpenByCrashedRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	d, _ := Open(path)
	// the second was stored for an alert only and never in the zone: it has no times there
	d.SQL.Exec(`INSERT INTO passes(hex, first_ts, last_ts, zone_enter_ts, zone_leave_ts) VALUES ('x', 1000, 5000, 2000, NULL), ('y', 1000, 5000, NULL, NULL)`)
	d.Close()
	w := NewWriter(func() string { return path })
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if count(t, w.db, `SELECT count(*) FROM passes WHERE zone_leave_ts = 5000`) != 1 {
		t.Fatal("open pass not closed")
	}
	if count(t, w.db, `SELECT count(*) FROM passes WHERE hex = 'y' AND zone_enter_ts IS NULL AND zone_leave_ts IS NULL`) != 1 {
		t.Fatal("a pass outside the zone got a time there")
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
	if positions(t, d) != 1 {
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

// holdWriteLock takes the write lock of the database file at path on its own connection, as
// a slow disk or another writer would: a write of the Writer waits until release is called.
func holdWriteLock(t *testing.T, path string) (release func()) {
	t.Helper()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := d.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	return func() {
		c.ExecContext(ctx, `ROLLBACK`)
		c.Close()
		d.Close()
	}
}

// waitUntil polls cond (under w.mu) until it holds.
func waitUntil(t *testing.T, w *Writer, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		w.mu.Lock()
		ok := cond()
		w.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

// fast fails if fn waits for the write in progress.
func fast(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s waits for the disk", what)
	}
}

// While a write is slow, Add, AddAlarm, AddBlocks, SystemEvent and Status return at once and
// what is being written stays visible; nothing is lost or written twice, also when the write
// fails, and what failed goes back in front of what came meanwhile.
func TestWriteWithoutLock(t *testing.T) {
	w, p := newW(t)
	w.FlushOnRead = 0
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if _, err := w.db.SQL.Exec(`CREATE TRIGGER fail_pass BEFORE INSERT ON passes WHEN NEW.hex = 'bad000'
		BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.mdb.SQL.Exec(`CREATE TRIGGER fail_ev BEFORE INSERT ON events WHEN NEW.level = 'fail'
		BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	alarm := func(rule string) AlarmRec { return AlarmRec{Rule: rule, TS: t0, Status: "sent"} }
	flush := func(at time.Time) chan error {
		done := make(chan error, 1)
		go func() { done <- w.Flush(at) }()
		return done
	}
	inMain := func() bool { return w.wSamples > 0 }
	inMetrics := func() bool { return w.wBlocks != nil }

	// Round 1: slow writes that succeed.
	addPass(w, 1, "abc001")
	w.AddAlarm(alarm("r1"))
	w.AddBlocks(rec(0, 1))
	w.SystemEvent(t0, "info", "ev1")
	relMain, relMet := holdWriteLock(t, *p), holdWriteLock(t, MetricsPath(*p))
	done := flush(t0.Add(time.Second))
	waitUntil(t, w, "the write of the overflight database", inMain)
	fast(t, "Add", func() { addPass(w, 2, "abc002") })
	fast(t, "AddAlarm", func() { w.AddAlarm(alarm("r2")) })
	fast(t, "SystemEvent", func() { w.SystemEvent(t0, "info", "ev2") })
	fast(t, "Status", func() {
		if st := w.Status(); st.Buffered != 2 {
			t.Errorf("buffered %d, want 2 (one being written)", st.Buffered)
		}
	})
	fast(t, "HasAlarm", func() {
		if ok, err := w.HasAlarm("r1", t0); err != nil || !ok {
			t.Errorf("alarm being written not seen: %v %v", ok, err)
		}
	})
	relMain()
	waitUntil(t, w, "the write of metrics.db", inMetrics)
	fast(t, "AddBlocks", func() { w.AddBlocks(append(rec(0, 7), rec(1, 1)...)) })
	fast(t, "ReadBlocks", func() {
		bs, _, err := w.ReadBlocks(rec(0, 0)[0].TS, rec(2, 0)[0].TS, figures.Minute)
		if err != nil || len(bs) != 2 || bs[0].Messages != 7 {
			t.Errorf("waiting blocks: %v %d", err, len(bs))
		}
	})
	relMet()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(t0.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM passes`); n != 2 {
		t.Fatalf("passes %d", n)
	}
	if n := count(t, w.db, `SELECT count(*) FROM alarms`); n != 2 {
		t.Fatalf("alarms %d", n)
	}
	if msgsAt(t, w.mdb, 0) != 7 || msgsAt(t, w.mdb, 1) != 1 {
		t.Fatal("blocks")
	}
	if count(t, w.mdb, `SELECT count(*) FROM events WHERE message IN ('ev1','ev2')`) != 2 {
		t.Fatal("events")
	}

	// Round 2: slow writes that fail.
	addPass(w, 3, "bad000")
	w.AddAlarm(alarm("r3"))
	w.SystemEvent(t0, "fail", "ev3")
	w.AddBlocks(rec(2, 1))
	relMain, relMet = holdWriteLock(t, *p), holdWriteLock(t, MetricsPath(*p))
	done = flush(t0.Add(3 * time.Second))
	waitUntil(t, w, "the write of the overflight database", inMain)
	fast(t, "Add", func() { addPass(w, 4, "abc004") })
	fast(t, "AddAlarm", func() { w.AddAlarm(alarm("r4")) })
	relMain()
	waitUntil(t, w, "the write of metrics.db", inMetrics)
	fast(t, "AddBlocks", func() { w.AddBlocks(append(rec(2, 9), rec(3, 1)...)) })
	fast(t, "SystemEvent", func() { w.SystemEvent(t0, "info", "ev4") })
	relMet()
	if err := <-done; err == nil {
		t.Fatal("expected failure")
	}
	w.mu.Lock()
	if len(w.queue) != 2 || w.queue[0].Pass.Key != 3 || w.queue[1].Pass.Key != 4 || w.weight != 4 {
		t.Errorf("queue after failure: %d events, weight %d", len(w.queue), w.weight)
	}
	if len(w.alarms) != 2 || w.alarms[0].Rule != "r3" || w.alarms[1].Rule != "r4" {
		t.Errorf("alarms after failure: %+v", w.alarms)
	}
	var order []string
	for _, e := range w.sys {
		if e.msg == "ev3" || e.msg == "ev4" {
			order = append(order, e.msg)
		}
	}
	if strings.Join(order, ",") != "ev3,ev4" {
		t.Errorf("events after failure: %v", order)
	}
	if len(w.blocks) != 2 || w.blocks[blockKey{figures.Minute, rec(2, 0)[0].TS}].Messages != 9 {
		t.Errorf("blocks after failure: %d", len(w.blocks))
	}
	w.mu.Unlock()
	if st := w.Status(); st.Buffered != 2 || st.OK {
		t.Errorf("status after failure: %+v", st)
	}

	// Without the faults everything is written once.
	for _, q := range []struct{ path, sql string }{{*p, `DROP TRIGGER fail_pass`}, {MetricsPath(*p), `DROP TRIGGER fail_ev`}} {
		d, err := sql.Open("sqlite", q.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(q.sql); err != nil {
			t.Fatal(err)
		}
		d.Close()
	}
	if err := w.Flush(t0.Add(3*time.Second + RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM passes`); n != 4 {
		t.Fatalf("passes %d", n)
	}
	if n := count(t, w.db, `SELECT count(DISTINCT rule_name) FROM alarms`); n != 4 {
		t.Fatalf("alarm rules %d", n)
	}
	if count(t, w.db, `SELECT count(*) FROM alarms`) != 4 || positions(t, w.db) != 4 {
		t.Fatal("alarms or positions written twice")
	}
	if msgsAt(t, w.mdb, 2) != 9 || msgsAt(t, w.mdb, 3) != 1 {
		t.Fatal("blocks")
	}
	if count(t, w.mdb, `SELECT count(*) FROM events WHERE message IN ('ev3','ev4')`) != 2 {
		t.Fatal("events")
	}
}

// Many states of an overflight in one write leave what one write per state leaves.
func TestOnlyNewestStateWritten(t *testing.T) {
	var dumps [2]string
	for k := range dumps {
		w, _ := newW(t)
		w.House = func() (float64, float64, bool) { return 50, 8, true }
		if err := w.Flush(t0); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 30; i++ {
			at := t0.Add(time.Duration(i) * time.Second)
			var evs []zone.Event
			for key := uint64(1); key <= 3; key++ {
				h := float64(3000 - i*50)
				p := zone.Pass{Key: key, Hex: "abc00" + string(rune('0'+key)), FirstTS: t0, LastTS: at, ZoneEnterTS: t0,
					MinDistM: float64(50000 - i*1000*int(key)), MinHeightM: &h, PositionCount: i + 1, Squawks: []string{"1000"}}
				kind := zone.Updated
				if i > 5 {
					p.Callsign = "EXA" + string(rune('0'+key))
				}
				if i == 20 && key == 2 || i == 29 && key == 3 { // 2 is seen again after its end
					kind, p.ZoneLeaveTS = zone.Closed, at
				}
				evs = append(evs, zone.Event{Kind: kind, Pass: p, Samples: []zone.Sample{{TS: at, Lat: 50 + float64(i)/100, Lon: 8, HeightM: &h, DistM: float64(i), Src: "adsb"}}})
			}
			w.Add(evs)
			if k == 0 || i == 12 {
				if err := w.Flush(at); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := w.Flush(t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		for id := int64(1); id <= 3; id++ {
			p, err := w.db.GetPass(id)
			if err != nil {
				t.Fatal(err)
			}
			tr, err := w.db.PassTrack(id)
			if err != nil || len(tr) != 30 {
				t.Fatal(len(tr), err)
			}
			b, _ := json.Marshal([]any{p, tr})
			dumps[k] += string(b)
		}
	}
	if dumps[0] != dumps[1] {
		t.Errorf("one write per state:\n%.600s\nall in one:\n%.600s", dumps[0], dumps[1])
	}
}
