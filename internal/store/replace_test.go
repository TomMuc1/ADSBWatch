package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/swap"
	"adsbwatch/internal/zone"
)

// otherDB makes a database file with one overflight of the given address next to path.
func otherDB(t *testing.T, path, hex string) string {
	t.Helper()
	src := filepath.Join(filepath.Dir(path), "src.restore.tmp")
	o := NewWriter(func() string { return src })
	if err := o.Flush(t0); err != nil {
		t.Fatal(err)
	}
	o.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(9, hex, 1), Samples: []zone.Sample{sample(1, 900)}}})
	if err := o.Close(t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	return src
}

func hexes(t *testing.T, w *Writer) string {
	t.Helper()
	db, err := w.DB()
	if err != nil {
		t.Fatal(err)
	}
	var s sql.NullString
	if err := db.SQL.QueryRow(`SELECT group_concat(hex) FROM passes`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func filled(t *testing.T) (*Writer, string) {
	t.Helper()
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	return w, *p
}

func TestReplaceWithEmpty(t *testing.T) {
	w, _ := newW(t)
	if _, err := w.Replace(t0, ""); err != ErrNoDB {
		t.Fatalf("no db: %v", err)
	}
	w, path := filled(t)
	air := filepath.Join(filepath.Dir(path), "aircraft.db")
	os.WriteFile(air, []byte("untouched"), 0o600)
	old, err := w.Replace(t0.Add(time.Second), "") // queued data is written first
	if err != nil {
		t.Fatal(err)
	}
	if old != path+swap.OldSuffix {
		t.Errorf("old %q", old)
	}
	if got := hexes(t, w); got != "" {
		t.Errorf("not empty: %s", got)
	}
	o, err := Open(old)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, o, `SELECT COUNT(*) FROM positions`); n != 2 {
		t.Errorf("old file has %d positions", n)
	}
	o.Close()
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 700)}}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '%event.db_replaced%'`); n != 1 {
		t.Errorf("%d events", n)
	}
	if b, _ := os.ReadFile(air); string(b) != "untouched" {
		t.Error("aircraft.db changed")
	}
}

func TestReplaceWithFileAndBack(t *testing.T) {
	w, path := filled(t)
	src := otherDB(t, path, "def456")
	old, err := w.Replace(t0.Add(time.Second), src)
	if err != nil {
		t.Fatal(err)
	}
	if got := hexes(t, w); got != "def456" {
		t.Fatalf("after replace: %s", got)
	}
	newOld, err := w.Replace(t0.Add(2*time.Second), old) // take it back
	if err != nil {
		t.Fatal(err)
	}
	if got := hexes(t, w); got != "abc123" {
		t.Errorf("after taking back: %s", got)
	}
	if err := swap.Remove(newOld); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.restore.tmp*"))
	if len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestReplaceWithBrokenFileRollsBack(t *testing.T) {
	w, path := filled(t)
	src := filepath.Join(filepath.Dir(path), "bad.restore.tmp")
	os.WriteFile(src, []byte(strings.Repeat("not a database ", 100)), 0o600)
	if _, err := w.Replace(t0.Add(time.Second), src); err == nil {
		t.Fatal("broken file accepted")
	}
	if got := hexes(t, w); got != "abc123" {
		t.Errorf("data lost: %q", got)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source gone: %v", err)
	}
	if _, err := os.Stat(path + swap.OldSuffix); !os.IsNotExist(err) {
		t.Error(".old left")
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 700)}}})
	if err := w.Flush(t0.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
}

// A backup made by an older version is migrated when it is put in place.
func TestReplaceMigratesOlderVersion(t *testing.T) {
	w, path := filled(t)
	src := filepath.Join(filepath.Dir(path), "v6.restore.tmp")
	db, err := sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{}, migrations[:6]...),
		`INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (1, 'f00001', 1000, 2000)`,
		`PRAGMA user_version = 6`) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	if _, err := w.Replace(t0.Add(time.Second), src); err != nil {
		t.Fatal(err)
	}
	now, _ := w.DB()
	if v, _ := now.Version(); v != SchemaVersion() {
		t.Errorf("version %d", v)
	}
	if got := hexes(t, w); got != "f00001" {
		t.Errorf("passes: %s", got)
	}
}

func TestReplaceNotEnoughSpaceChangesNothing(t *testing.T) {
	w, path := filled(t)
	src := otherDB(t, path, "def456")
	old := freeBytes
	freeBytes = func(string) (uint64, error) { return 100, nil }
	defer func() { freeBytes = old }()
	if _, err := w.Replace(t0.Add(time.Second), src); err == nil || !strings.Contains(err.Error(), "Not enough free space") {
		t.Fatalf("err %v", err)
	}
	if got := hexes(t, w); got != "abc123" {
		t.Errorf("data lost: %q", got)
	}
	if _, err := w.Replace(t0.Add(2*time.Second), ""); err != nil { // clearing needs no space
		t.Errorf("clear: %v", err)
	}
}

func TestReplaceWhileWriting(t *testing.T) { // run with -race
	w, _ := newW(t)
	w.Flush(t0)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(uint64(100+i), "abc123", 1), Samples: []zone.Sample{sample(i, 900)}}})
			w.Flush(t0.Add(time.Duration(i+1) * time.Second))
		}
	}()
	_, err := w.Replace(t0.Add(30*time.Minute), "")
	if err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

// A page still reading keeps its connection to the old file. Closing it later must not
// take the log of the new database away, so nothing is replaced until it is done.
func TestReplaceWaitsForReaders(t *testing.T) {
	defer func(d time.Duration) { readersWait = d }(readersWait)
	readersWait = 100 * time.Millisecond
	w, path := filled(t)
	w.Flush(t0.Add(time.Second))
	w.recalcWG.Wait()
	rows, err := w.db.SQL.Query(`SELECT ts FROM positions`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no rows")
	}
	// Written while the page is reading, so it cannot leave the log.
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 900)}}})
	if _, err := w.Replace(t0.Add(2*time.Second), ""); err == nil {
		t.Fatal("replaced while a page was reading")
	}
	if _, err := os.Stat(path + swap.OldSuffix); !os.IsNotExist(err) {
		t.Error(".old left behind")
	}
	if err := w.Flush(t0.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	w.recalcWG.Wait()
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 2 {
		t.Errorf("%d passes after the refused replacement", n)
	}

	// A reader that finishes in time only delays it.
	readersWait = 10 * time.Second
	if rows, err = w.db.SQL.Query(`SELECT ts FROM positions`); err != nil {
		t.Fatal(err)
	}
	rows.Next()
	old := rows
	go func() { time.Sleep(200 * time.Millisecond); old.Close() }()
	if _, err := w.Replace(t0.Add(4*time.Second), ""); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(3, "0a0b0c", 1), Samples: []zone.Sample{sample(9, 900)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(t0.Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Errorf("%d passes in the new database", n)
	}
}

// Each clear empties its own file only (SPEC 8).
func TestClearKeepsTheOtherFile(t *testing.T) {
	w, _ := filled(t)
	w.AddMetrics(rec(0, 1))
	if err := w.Flush(t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := w.ClearMetrics(t0.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(t0.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := hexes(t, w); got != "abc123" {
		t.Errorf("overflights after clearing metrics.db: %q", got)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM metrics`); n != 0 {
		t.Errorf("%d reception values left", n)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events`); n != 1 {
		t.Errorf("%d events, want only the one of the clear", n)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '%event.metricsdb_cleared%'`); n != 1 {
		t.Error("no event of the clear")
	}
	if _, err := os.Stat(w.mdb.Path + swap.OldSuffix); !os.IsNotExist(err) {
		t.Error(".old of metrics.db left")
	}

	w.AddMetrics(rec(1, 2))
	if _, err := w.Replace(t0.Add(4*time.Second), ""); err != nil {
		t.Fatal(err)
	}
	if got := hexes(t, w); got != "" {
		t.Errorf("overflights not cleared: %q", got)
	}
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM metrics`); n != 1 {
		t.Errorf("clearing the overflights changed metrics.db: %d values", n)
	}
}
