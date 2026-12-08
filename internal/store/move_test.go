package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/zone"
)

// v7DB is a synthetic overflight database of release 1.10.0 (schema 7, built from the
// migration list) with one pass, two positions, an alarm, reception values of all three
// resolutions and three system events.
func v7DB(t *testing.T, p string) {
	t.Helper()
	d := openAt(t, p, 7)
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO passes(id, hex, callsign, first_ts) VALUES (1, 'abc123', 'DLH1', 1000)`,
		`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (1, 1000, 50, 8), (1, 2000, 50.1, 8.1)`,
		`INSERT INTO alarms(pass_id, rule_name, ts, status) VALUES (1, 'R', 2000, 'sent')`,
		`INSERT INTO metrics(res, ts, data) VALUES (60, 60000, x'01'), (60, 120000, x'02'), (300, 0, x'03'), (3600, 0, x'04')`,
		`INSERT INTO events(id, ts, level, message) VALUES (1, 1000, 'info', 'a'), (2, 2000, 'warn', 'b'), (5, 3000, 'error', NULL)`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

func tableExists(t *testing.T, d *DB, name string) bool {
	return count(t, d, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='`+name+`'`) == 1
}

func openM(t *testing.T, p string) *DB {
	t.Helper()
	m, err := OpenMetrics(MetricsPath(p))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func TestMoveFromRelease110(t *testing.T) {
	p := filepath.Join(t.TempDir(), "adsbwatch.db")
	v7DB(t, p)
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || d.MoveErr != nil || d.Moved != 7 {
		t.Fatalf("version %d, move %v, %d moved", v, d.MoveErr, d.Moved)
	}
	if tableExists(t, d, "metrics") || tableExists(t, d, "events") {
		t.Fatal("tables left in adsbwatch.db")
	}
	for tbl, want := range map[string]int{"passes": 1, "positions": 2, "alarms": 1} {
		if n := count(t, d, `SELECT count(*) FROM `+tbl); n != want {
			t.Errorf("%s: %d rows", tbl, n)
		}
	}
	m := openM(t, p)
	if n := count(t, m, `SELECT count(*) FROM metrics`); n != 4 {
		t.Errorf("metrics: %d", n)
	}
	if n := count(t, m, `SELECT count(*) FROM events WHERE (id, ts) IN (VALUES (1, 1000), (2, 2000), (5, 3000))`); n != 3 {
		t.Errorf("events with their id: %d", n)
	}
	if v, _ := m.Version(); v != MetricsSchemaVersion() {
		t.Errorf("metrics.db version %d", v)
	}
}

// An abort after metrics.db was committed and before the tables were dropped: the next
// start copies again without duplicates.
func TestMoveRepeatedAfterAbort(t *testing.T) {
	p := filepath.Join(t.TempDir(), "adsbwatch.db")
	v7DB(t, p)
	d := openAt(t, p, 7)
	if err := d.moveOut(nil); err != nil || d.Moved != 7 {
		t.Fatalf("first copy: %v, %d", err, d.Moved)
	}
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || d.Moved != 0 {
		t.Fatalf("version %d, %d copied twice", v, d.Moved)
	}
	m := openM(t, p)
	if n, e := count(t, m, `SELECT count(*) FROM metrics`), count(t, m, `SELECT count(*) FROM events`); n != 4 || e != 3 {
		t.Fatalf("%d values, %d events", n, e)
	}
}

// Values already in metrics.db are newer and win; an event id that is taken gives the moved
// event a new id instead of losing it.
func TestMoveIntoUsedMetricsDB(t *testing.T) {
	p := filepath.Join(t.TempDir(), "adsbwatch.db")
	v7DB(t, p)
	m := openM(t, p)
	for _, q := range []string{
		`INSERT INTO metrics(res, ts, data) VALUES (60, 120000, x'ff')`,
		`INSERT INTO events(id, ts, level, message) VALUES (1, 9000, 'info', 'newer'), (2, 2000, 'warn', 'b')`,
	} {
		if _, err := m.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.Moved != 5 { // 3 new values, events "a" (new id) and the one without message
		t.Fatalf("moved %d", d.Moved)
	}
	var data []byte
	m.SQL.QueryRow(`SELECT data FROM metrics WHERE res = 60 AND ts = 120000`).Scan(&data)
	if len(data) != 1 || data[0] != 0xff {
		t.Errorf("newer value replaced: %x", data)
	}
	if n := count(t, m, `SELECT count(*) FROM events`); n != 4 {
		t.Errorf("events: %d", n)
	}
	if n := count(t, m, `SELECT count(*) FROM events WHERE message = 'a' AND id > 2`); n != 1 {
		t.Errorf("event with a taken id: %d", n)
	}
}

// metrics.db cannot be opened when the overflight database is upgraded: the database stays at
// schema 7 and is used, passes are written, reception values wait; once metrics.db works the
// move is finished before anything else is written there.
func TestMoveWaitsForMetricsDB(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "adsbwatch.db")
	v7DB(t, p)
	mp := MetricsPath(p)
	if err := os.Mkdir(mp, 0o700); err != nil { // a folder where the file belongs
		t.Fatal(err)
	}
	w := NewWriter(func() string { return p })
	t.Cleanup(w.recalcWG.Wait)
	addPass(w, 2, "def456")
	w.AddMetrics(rec(0, 1))
	if err := w.Flush(t0); err == nil {
		t.Fatal("expected the failure of metrics.db")
	}
	if w.db == nil || w.db.MoveErr == nil {
		t.Fatalf("overflight database not in use or move not pending: %v", w.db)
	}
	if v, _ := w.db.Version(); v != 7 || count(t, w.db, `SELECT count(*) FROM passes`) != 2 {
		t.Fatalf("version %d, passes %d", v, count(t, w.db, `SELECT count(*) FROM passes`))
	}
	if len(w.metrics) != 1 || len(w.queue) != 0 {
		t.Fatalf("waiting: %d values, %d passes", len(w.metrics), len(w.queue))
	}
	st := w.Status()
	if st.OK || !st.Failing || !strings.Contains(i18n.Unpack("en", st.Error), "metrics.db") {
		t.Fatalf("status %+v", st)
	}
	os.Remove(mp)
	if err := w.Flush(t0.Add(RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if v, _ := w.db.Version(); v != SchemaVersion() || w.db.MoveErr != nil {
		t.Fatalf("version %d, %v", v, w.db.MoveErr)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM events WHERE (id, ts) IN (VALUES (1, 1000), (2, 2000), (5, 3000))`); n != 3 {
		t.Errorf("moved events lost their ids: %d", n)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM metrics`); n != 5 {
		t.Errorf("values: %d", n)
	}
	if evCount(t, w, `{"k":"event.metrics_moved","a":{"n":"7"}}`) != 1 || evCount(t, w, `{"k":"event.metricsdb_back"%`) != 1 ||
		evCount(t, w, `{"k":"event.metricsdb_unreachable"%`) != 1 {
		t.Error("system events missing")
	}
	if st := w.Status(); !st.OK {
		t.Errorf("status %+v", st)
	}
}

// After the move metrics.db fails on its own: the overflight database goes on.
func TestMetricsDBFailsAlone(t *testing.T) {
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.mdb.Close()
	w.mdb = nil
	w.mu.Unlock()
	mp := MetricsPath(*p)
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(mp + s)
	}
	os.WriteFile(mp, []byte("not a database, but long enough to be read as one"), 0o600)
	addPass(w, 1, "abc123")
	w.AddMetrics(rec(0, 1))
	if err := w.Flush(t0.Add(time.Minute)); err == nil {
		t.Fatal("expected failure")
	}
	if count(t, w.db, `SELECT count(*) FROM passes`) != 1 || len(w.metrics) != 1 {
		t.Fatalf("passes %d, waiting values %d", count(t, w.db, `SELECT count(*) FROM passes`), len(w.metrics))
	}
	// The overflight database keeps its own rhythm: not due again before FlushEvery.
	w.FlushEvery = time.Hour
	addPass(w, 2, "def456")
	w.Tick(t0.Add(2 * time.Minute))
	if len(w.queue) != 1 {
		t.Errorf("overflights written with the retries of metrics.db")
	}
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(mp + s)
	}
	if err := w.Tick(t0.Add(2*time.Minute + RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if w.mdb == nil || count(t, w.mdb, `SELECT count(*) FROM metrics`) != 1 {
		t.Fatal("values not written after metrics.db came back")
	}
}

// The overflight database fails alone: system events and values go on into metrics.db.
func TestOverflightDBFailsAlone(t *testing.T) {
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.db.Close()
	w.db = nil
	w.mu.Unlock()
	w.Open = func(string) (*DB, error) { return nil, os.ErrPermission }
	addPass(w, 1, "abc123")
	w.AddMetrics(rec(0, 1))
	if err := w.Flush(t0.Add(time.Minute)); err == nil {
		t.Fatal("expected failure")
	}
	if len(w.queue) != 1 || len(w.metrics) != 0 || count(t, w.mdb, `SELECT count(*) FROM metrics`) != 1 {
		t.Fatalf("waiting passes %d, values %d", len(w.queue), len(w.metrics))
	}
	if evCount(t, w, `{"k":"event.db_unreachable"%`) != 1 {
		t.Error("outage of the overflight database not recorded in metrics.db")
	}
	_ = p
}

func TestMetricsPathBesideDatabase(t *testing.T) {
	if got := MetricsPath("/data/x/my.db"); got != "/data/x/metrics.db" {
		t.Error(got)
	}
	if got := MetricsPath("/data/x/metrics.db"); got == "/data/x/metrics.db" {
		t.Error("same file")
	}
}

func TestInspectMetrics(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "adsbwatch.db")
	if mi := InspectMetrics(MetricsPath(p)); mi.Exists || mi.Valid {
		t.Errorf("missing: %+v", mi)
	}
	v7DB(t, p)
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	mi := InspectMetrics(MetricsPath(p))
	if !mi.Exists || !mi.Valid || mi.Size <= 0 || mi.Events != 3 || mi.Since != 0 || mi.Last != 120000 {
		t.Errorf("%+v", mi)
	}
	os.WriteFile(filepath.Join(dir, "x.db"), []byte("SQLite format 3\x00 but nothing else of a database file here"), 0o600)
	if mi := InspectMetrics(filepath.Join(dir, "x.db")); mi.Valid || mi.Error == "" {
		t.Errorf("broken: %+v", mi)
	}
}

func TestReplaceWithOldBackupMovesItsValues(t *testing.T) {
	w, p := newW(t)
	addPass(w, 1, "abc123")
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "backup.db")
	v7DB(t, old)
	prev, err := w.Replace(t0.Add(time.Minute), old)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(prev)
	if v, _ := w.db.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM metrics`); n != 4 {
		t.Errorf("values of the backup: %d", n)
	}
	if evCount(t, w, `{"k":"event.metrics_moved"%`) != 1 {
		t.Error("move not recorded")
	}
	_ = p
	_ = zone.Closed
}
