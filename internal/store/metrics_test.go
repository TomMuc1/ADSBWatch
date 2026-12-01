package store

import (
	"archive/zip"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/metrics"
	"adsbwatch/internal/zone"
)

var minute0 = t0.Truncate(time.Minute)

// rec is minute number i with msgs = v.
func rec(i int, v float32) *metrics.Record {
	r := &metrics.Record{TS: minute0.Add(time.Duration(i) * time.Minute), Values: metrics.NoValues()}
	r.Values[metrics.Msgs] = metrics.Value{Avg: v, Min: v, Max: v}
	return r
}

func msgsAt(t *testing.T, d *DB, i int) float32 {
	t.Helper()
	var b []byte
	if err := d.SQL.QueryRow(`SELECT data FROM metrics WHERE res = 60 AND ts = ?`, rec(i, 0).TS.UnixMilli()).Scan(&b); err != nil {
		t.Fatalf("minute %d: %v", i, err)
	}
	v := metrics.Decode(b)
	return v[metrics.Msgs].Avg
}

func TestMigrationV5ToV6AddsMetrics(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v5.db")
	saved := migrations
	migrations = saved[:5]
	d, err := Open(p)
	migrations = saved
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO passes(id, hex, callsign, einsatz) VALUES (1, '3c6444', 'DLH1', 'mil')`,
		`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (1, 1000, 50, 8)`,
		`INSERT INTO alarms(pass_id, rule_name, ts) VALUES (1, 'R', 1000)`,
		`INSERT INTO events(ts, level, message) VALUES (1000, 'info', 'x')`,
		`INSERT INTO meta(key, value) VALUES ('k', 'v')`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if v, _ := d.Version(); v != 5 {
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
	for _, tbl := range []string{"passes", "positions", "alarms", "events", "meta"} {
		if n := count(t, d, `SELECT count(*) FROM `+tbl); n != 1 {
			t.Errorf("%s: %d rows", tbl, n)
		}
	}
	if n := count(t, d, `SELECT count(*) FROM metrics`); n != 0 {
		t.Errorf("metrics: %d rows", n)
	}
}

func TestMetricsWrittenAlone(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(t0); err != nil { // writes the "opened" event
		t.Fatal(err)
	}
	w.AddMetrics(nil)
	w.AddMetrics(rec(0, 1))
	w.AddMetrics(rec(1, 2))
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != 2 || len(w.metrics) != 0 {
		t.Fatalf("rows %d, waiting %d", n, len(w.metrics))
	}
	w.AddMetrics(rec(1, 7)) // the same minute again
	if err := w.Close(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	d, err := Open(w.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT count(*) FROM metrics`); n != 2 || msgsAt(t, d, 1) != 7 {
		t.Fatalf("after replace: %d rows", n)
	}
}

func TestMetricsAloneNeverWriteOnRead(t *testing.T) {
	w, _ := newW(t)
	w.FlushEvery, w.FlushOnRead = time.Hour, time.Minute
	w.Now = func() time.Time { return t0.Add(10 * time.Minute) }
	w.Flush(t0)
	w.Flush(t0) // nothing left to write
	w.AddMetrics(rec(0, 1))
	last := w.lastAttempt
	if _, err := w.DB(); err != nil || !w.lastAttempt.Equal(last) {
		t.Fatalf("reading wrote: %v", err)
	}
	if err := w.Tick(t0.Add(59 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != 0 {
		t.Fatalf("written too early: %d", n)
	}
	w.Tick(t0.Add(61 * time.Minute))
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != 1 {
		t.Fatalf("not written with the periodic write: %d", n)
	}
}

// commits counts the transactions in the write-ahead log of the database at path:
// frames that carry the database size end a transaction.
func commits(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 32 {
		return 0
	}
	page := int(binary.BigEndian.Uint32(b[8:]))
	n := 0
	for off := 32; off+24+page <= len(b); off += 24 + page {
		if binary.BigEndian.Uint32(b[off+4:]) != 0 {
			n++
		}
	}
	return n
}

func TestFlushIsOneTransaction(t *testing.T) {
	w, p := newW(t)
	w.Flush(t0)
	w.Flush(t0)
	w.recalcWG.Wait()
	if _, err := w.db.SQL.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		w.AddMetrics(rec(i, 1))
	}
	addPass(w, 1, "abc123")
	w.AddAlarm(AlarmRec{Rule: "R", Hex: "abc123", TS: t0, Trigger: t0, Status: "gesendet"})
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := commits(t, *p); n != 1 {
		t.Fatalf("%d transactions", n)
	}
	// Nothing waiting: no transaction at all.
	w.Flush(t0.Add(2 * time.Hour))
	if n := commits(t, *p); n != 1 {
		t.Fatalf("empty flush wrote: %d transactions", n)
	}
}

func TestMetricsBufferWhileDatabaseIsGone(t *testing.T) {
	cur := "/dev/null/nope/a.db"
	good := filepath.Join(t.TempDir(), "g.db")
	w := NewWriter(func() string { return cur })
	t.Cleanup(w.recalcWG.Wait)
	addPass(w, 1, "abc123")
	if err := w.Flush(t0); err == nil {
		t.Fatal("expected failure")
	}
	for i := 0; i < maxMetrics+100; i++ {
		w.AddMetrics(rec(i, float32(i)))
	}
	if len(w.metrics) != maxMetrics || len(w.queue) != 1 || w.dropped != 0 {
		t.Fatalf("waiting: %d records, %d passes, %d dropped", len(w.metrics), len(w.queue), w.dropped)
	}
	if err := w.Flush(t0.Add(RetryEvery)); err == nil || len(w.metrics) != maxMetrics {
		t.Fatalf("records lost on failure: %v, %d", err, len(w.metrics))
	}
	cur = good
	if err := w.Flush(t0.Add(2 * RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != maxMetrics || count(t, w.db, `SELECT count(*) FROM positions`) != 1 {
		t.Fatalf("rows %d", n)
	}
	if n := count(t, w.db, `SELECT count(*) FROM metrics WHERE ts < `+strconv.FormatInt(rec(100, 0).TS.UnixMilli(), 10)); n != 0 {
		t.Errorf("oldest records not dropped: %d", n)
	}
	w.Close(t0.Add(time.Hour))
}

func TestMetricsFailedWriteKeepsEverything(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	if _, err := w.db.SQL.Exec(`ALTER TABLE metrics RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	addPass(w, 1, "abc123")
	w.AddMetrics(rec(0, 1))
	if err := w.Flush(t0.Add(time.Minute)); err == nil {
		t.Fatal("expected failure")
	}
	if len(w.metrics) != 1 || len(w.queue) != 1 {
		t.Fatalf("buffers: %d records, %d passes", len(w.metrics), len(w.queue))
	}
}

func TestMetricsOnPathChange(t *testing.T) {
	w, p := newW(t)
	first := *p
	w.Flush(t0)
	w.AddMetrics(rec(0, 1))
	*p = filepath.Join(t.TempDir(), "new.db")
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// What waited belongs to the old database; the new one starts afresh.
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != 0 {
		t.Errorf("new database has %d records", n)
	}
	old, err := Open(first)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if msgsAt(t, old, 0) != 1 {
		t.Error("record not in the old database")
	}
}

func TestRotateTakesMetricsAlong(t *testing.T) {
	w, p := newW(t)
	w.Flush(t0)
	w.AddMetrics(rec(0, 1))
	w.Flush(t0.Add(time.Minute))
	if _, err := w.db.SQL.Exec(`INSERT INTO metrics(res, ts, data) VALUES (3600, 0, x'00')`); err != nil {
		t.Fatal(err)
	}
	w.AddMetrics(rec(1, 2)) // still waiting
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(0, 900)}}})
	info, err := w.Rotate(t0.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-info.Done; err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM metrics`); n != 3 || msgsAt(t, w.db, 0) != 1 || msgsAt(t, w.db, 1) != 2 {
		t.Fatalf("new database: %d records", n)
	}
	if n := count(t, w.db, `SELECT count(*) FROM passes`); n != 0 {
		t.Errorf("new database has %d passes", n)
	}
	ents, _ := os.ReadDir(filepath.Dir(*p))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "adsbwatch-") && !strings.HasSuffix(e.Name(), ".zip") {
			t.Errorf("left over: %s", e.Name())
		}
	}
	// the archive still opens and has its passes
	zr, err := zip.OpenReader(info.Archive)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	f, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	restored := filepath.Join(t.TempDir(), "r.db")
	os.WriteFile(restored, b, 0o600)
	old, err := Open(restored)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if count(t, old, `SELECT count(*) FROM positions`) != 1 || count(t, old, `SELECT count(*) FROM metrics`) != 3 {
		t.Error("archive incomplete")
	}
}

func TestRotateContinuesWhenMetricsCannotBeCopied(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	if _, err := w.db.SQL.Exec(`DROP TABLE metrics`); err != nil {
		t.Fatal(err)
	}
	info, err := w.Rotate(t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-info.Done; err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT count(*) FROM events WHERE message LIKE '%event.metrics_copy_failed%'`); n != 1 {
		t.Errorf("failure reported %d times", n)
	}
}
