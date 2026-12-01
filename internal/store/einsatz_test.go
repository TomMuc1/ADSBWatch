package store

import (
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/zone"
)

func einsatzOf(t *testing.T, d *DB, hex string) (string, string) {
	t.Helper()
	var c, g string
	if err := d.SQL.QueryRow(`SELECT COALESCE(einsatz,''), COALESCE(einsatz_grund,'') FROM passes WHERE hex = ?`, hex).Scan(&c, &g); err != nil {
		t.Fatal(err)
	}
	return c, g
}

func metaVersion(d *DB) string {
	var v string
	d.SQL.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaEinsatzVersion).Scan(&v)
	return v
}

func TestMigrationV4ToV5AddsEinsatz(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v4.db")
	d, _ := Open(p)
	undoV7(t, d)
	d.SQL.Exec(`DROP INDEX passes_einsatz`)
	d.SQL.Exec(`ALTER TABLE passes DROP COLUMN einsatz`)
	d.SQL.Exec(`ALTER TABLE passes DROP COLUMN einsatz_grund`)
	d.SQL.Exec(`DROP TABLE meta`)
	d.SQL.Exec(`DROP TABLE metrics`)
	d.SQL.Exec(`PRAGMA user_version = 4`)
	d.SQL.Exec(`INSERT INTO passes(hex, callsign) VALUES ('3c6444', 'GAF681')`)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	if c, _ := einsatzOf(t, d, "3c6444"); c != "" {
		t.Fatalf("migration must not classify, got %q", c)
	}
	if n := count(t, d, `SELECT count(*) FROM meta`); n != 0 {
		t.Fatalf("meta rows %d", n)
	}
}

func TestWriterStoresEinsatz(t *testing.T) {
	w, _ := newW(t)
	w.Enrich = func(hex string) (string, string, string, string, string) {
		if hex == "3f4001" {
			return "54+01", "A400", "", "Luftwaffe", "10"
		}
		return "", "", "", "", ""
	}
	mil := pass(1, "3f4001", 1)
	plain := pass(2, "3c6444", 1)
	plain.Squawks = []string{"1000"}
	w.Add([]zone.Event{
		{Kind: zone.Started, Pass: mil, Samples: []zone.Sample{sample(0, 900)}},
		{Kind: zone.Started, Pass: plain, Samples: []zone.Sample{sample(0, 900)}},
	})
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if c, g := einsatzOf(t, w.db, "3f4001"); c != einsatz.Mil || g != "piaware_mil, registration, operator, hexblock:DE" {
		t.Fatalf("mil: %q %q", c, g)
	}
	if c, g := einsatzOf(t, w.db, "3c6444"); c != "" || g != "" {
		t.Fatalf("plain must be NULL: %q %q", c, g)
	}
	// update of an open pass re-classifies (squawk 0020 appears later)
	plain.Squawks = []string{"1000", "0020"}
	w.Add([]zone.Event{{Kind: zone.Updated, Pass: plain, Samples: []zone.Sample{sample(1, 800)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if c, g := einsatzOf(t, w.db, "3c6444"); c != einsatz.GovMaybe || g != "squawk_0020" {
		t.Fatalf("update: %q %q", c, g)
	}
}

func TestRecalcEinsatz(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// more than one block; every 7th is a rescue helicopter, one stale value must be cleared
	const n = recalcBlock + 234
	tx, _ := d.SQL.Begin()
	for i := 0; i < n; i++ {
		cs := "DLH" + strconv.Itoa(i)
		if i%7 == 0 {
			cs = "CHX" + strconv.Itoa(i)
		}
		tx.Exec(`INSERT INTO passes(hex, callsign, squawks) VALUES (?, ?, '1000')`, "3c"+strconv.Itoa(1000+i), cs)
	}
	tx.Exec(`INSERT INTO passes(hex, callsign, einsatz, einsatz_grund) VALUES ('3c9999', 'DLH9', 'mil', 'alt')`)
	tx.Exec(`INSERT INTO passes(hex, callsign, operator) VALUES ('aaaaaa', 'XYZ1', 'Old Operator')`)
	tx.Commit()
	peek := func(hex string) (string, string, string) {
		if hex == "aaaaaa" {
			return "", "", "10" // flags only from the aircraft database, stored operator kept
		}
		return "", "", ""
	}
	blocks := 0
	guard := func(fn func() error) error { blocks++; return fn() }
	got, err := RecalcEinsatz(d, peek, guard)
	if err != nil {
		t.Fatal(err)
	}
	if got != n+2 {
		t.Fatalf("evaluated %d, want %d", got, n+2)
	}
	if blocks < 4 { // version check, 2 blocks, final step
		t.Fatalf("guard called %d times", blocks)
	}
	if c, g := einsatzOf(t, d, "3c1000"); c != einsatz.Gov || g != "callsign:CHX" {
		t.Fatalf("CHX: %q %q", c, g)
	}
	if c, _ := einsatzOf(t, d, "3c1001"); c != "" {
		t.Fatalf("DLH: %q", c)
	}
	if c, g := einsatzOf(t, d, "3c9999"); c != "" || g != "" {
		t.Fatalf("stale value not cleared: %q %q", c, g)
	}
	if c, _ := einsatzOf(t, d, "aaaaaa"); c != einsatz.Mil {
		t.Fatalf("flags from peek: %q", c)
	}
	if v := metaVersion(d); v != strconv.Itoa(einsatz.Version) {
		t.Fatalf("meta %q", v)
	}
	if count(t, d, `SELECT count(*) FROM events WHERE message LIKE '{"k":"event.mission_reevaluated"%'`) != 1 {
		t.Fatal("event missing")
	}
	// same version: nothing to do, no second event
	if got, err := RecalcEinsatz(d, peek, nil); err != nil || got != 0 {
		t.Fatalf("second run: %d %v", got, err)
	}
	if count(t, d, `SELECT count(*) FROM events`) != 1 {
		t.Fatal("second event")
	}
	// rule version changed: runs again
	d.SQL.Exec(`UPDATE meta SET value = '0'`)
	if got, _ := RecalcEinsatz(d, peek, nil); got != n+2 {
		t.Fatalf("after version change: %d", got)
	}
}

func TestRecalcEinsatzEmptyDBSetsVersionWithoutEvent(t *testing.T) {
	d, _ := Open(filepath.Join(t.TempDir(), "e.db"))
	defer d.Close()
	if got, err := RecalcEinsatz(d, nil, nil); err != nil || got != 0 {
		t.Fatalf("%d %v", got, err)
	}
	if metaVersion(d) != strconv.Itoa(einsatz.Version) || count(t, d, `SELECT count(*) FROM events`) != 0 {
		t.Fatal("version not set or event written")
	}
}

func TestWriterRecalcsAfterOpenAndStopsWhenReplaced(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.db")
	d, _ := Open(old)
	d.SQL.Exec(`INSERT INTO passes(hex, callsign) VALUES ('3ea001', 'GAF1')`)
	d.Close()
	path := old
	w := NewWriter(func() string { return path })
	defer w.Close(t0)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if c, _ := einsatzOf(t, w.db, "3ea001"); c != einsatz.Mil {
		t.Fatalf("not re-evaluated after open: %q", c)
	}
	if count(t, w.db, `SELECT count(*) FROM events WHERE message LIKE '{"k":"event.mission_reevaluated","a":{%"n":"1"%'`) != 1 {
		t.Fatal("event missing")
	}
	// a stale database is refused by the guard
	w.mu.Lock()
	cur := w.db
	w.db = nil
	w.mu.Unlock()
	cur.SQL.Exec(`DELETE FROM meta`)
	w.recalcEinsatz(cur, false) // must stop at once (logs "abgebrochen")
	if metaVersion(cur) != "" {
		t.Fatal("stale run must not write")
	}
	w.mu.Lock()
	w.db = cur
	w.mu.Unlock()
}

func TestWriterReclassify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	d, _ := Open(path)
	d.SQL.Exec(`INSERT INTO passes(hex, callsign) VALUES ('abc001', 'XYZ1')`)
	d.Close()
	var military atomic.Bool // what the aircraft list says
	w := NewWriter(func() string { return path })
	w.Peek = func(string) (string, string, string) {
		if military.Load() {
			return "", "", "10"
		}
		return "", "", ""
	}
	defer w.Close(t0)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	check := func(step, want string) {
		t.Helper()
		w.recalcWG.Wait()
		if c, _ := einsatzOf(t, w.db, "abc001"); c != want {
			t.Fatalf("%s: %q, want %q", step, c, want)
		}
		if v := metaVersion(w.db); v != strconv.Itoa(einsatz.Version) {
			t.Fatalf("%s: meta %q", step, v)
		}
	}
	check("before import", "")

	military.Store(true)
	w.Reclassify()
	check("after import", einsatz.Mil)
	military.Store(false)
	w.Reclassify()
	check("after remove", "")
	if n := count(t, w.db, `SELECT count(*) FROM events WHERE message LIKE '{"k":"event.mission_reevaluated"%'`); n != 3 {
		t.Fatalf("events: %d, want 3 (open, import, remove)", n)
	}

	// without an open database: done at the next open
	w.mu.Lock()
	w.db.Close()
	w.db = nil
	w.mu.Unlock()
	military.Store(true)
	w.Reclassify()
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("after reopen", einsatz.Mil)

	// path changed, the new database (same rule version) not opened yet: it is the one to do
	other := filepath.Join(t.TempDir(), "o.db")
	o, _ := Open(other)
	o.SQL.Exec(`INSERT INTO passes(hex, callsign) VALUES ('abc001', 'XYZ1')`)
	o.SQL.Exec(`INSERT INTO meta(key, value) VALUES (?, ?)`, metaEinsatzVersion, strconv.Itoa(einsatz.Version))
	o.Close()
	w.recalcWG.Wait()
	path = other
	w.Reclassify()
	if err := w.Flush(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("after path change", einsatz.Mil)
}

func TestListPassesEinsatzFilter(t *testing.T) {
	d, _ := Open(filepath.Join(t.TempDir(), "f.db"))
	defer d.Close()
	for _, r := range [][2]string{{"a1", "mil"}, {"a2", "mil?"}, {"a3", "gov"}, {"a4", "gov?"}, {"a5", ""}} {
		d.SQL.Exec(`INSERT INTO passes(hex, einsatz, einsatz_grund) VALUES (?, NULLIF(?,''), NULLIF(?,''))`, r[0], r[1], "Grund "+r[1])
	}
	for f, want := range map[string]int{"": 5, "any": 4, "mil": 2, "gov": 2, "bogus": 5} {
		_, total, err := d.ListPasses(PassFilter{Einsatz: f}, "", false, 0, PerPage)
		if err != nil || total != want {
			t.Errorf("filter %q: %d %v, want %d", f, total, err, want)
		}
	}
	got, _, _ := d.ListPasses(PassFilter{Einsatz: "gov"}, "hex", false, 0, PerPage)
	if len(got) != 2 || got[0].Einsatz != "gov" || got[0].EinsatzGrund != "Grund gov" || got[1].Einsatz != "gov?" {
		t.Fatalf("%+v", got)
	}
}
