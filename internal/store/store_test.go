package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCreatesSchemaWALAndForeignKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "a b#?.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	var mode string
	d.SQL.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	var fk int
	d.SQL.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if mode != "wal" || fk != 1 {
		t.Fatalf("mode=%s fk=%d", mode, fk)
	}
	for _, tbl := range []string{"passes", "positions", "alarms", "meta"} {
		var n int
		if err := d.SQL.QueryRow(`SELECT count(*) FROM ` + tbl).Scan(&n); err != nil {
			t.Fatalf("%s: %v", tbl, err)
		}
	}
	var idx int
	d.SQL.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name LIKE 'passes_%'`).Scan(&idx)
	if idx != 7 { // v1: 6, v5: passes_einsatz
		t.Fatalf("indexes %d", idx)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v %v", fi, err)
	}
	// A new database has nothing to move: metrics.db is not touched.
	if _, err := os.Stat(MetricsPath(p)); !os.IsNotExist(err) {
		t.Fatalf("metrics.db created: %v", err)
	}
}

// openAt creates a database of schema version v from the migration list (a synthetic
// database of an older release).
func openAt(t *testing.T, p string, v int) *DB {
	t.Helper()
	d, err := openFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.migrate(migrations[:v], nil); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCascadeDeleteAndForeignKeyEnforced(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.SQL.Exec(`INSERT INTO positions(pass_id, ts) VALUES (99, 1)`); err == nil {
		t.Fatal("position without pass must be rejected")
	}
	d.SQL.Exec(`INSERT INTO passes(id, hex) VALUES (1, 'abc123')`)
	d.SQL.Exec(`INSERT INTO positions(pass_id, ts) VALUES (1, 1)`)
	if _, err := d.SQL.Exec(`INSERT INTO positions(pass_id, ts) VALUES (1, 1)`); err == nil {
		t.Fatal("duplicate (pass_id, ts) must be rejected")
	}
	d.SQL.Exec(`DELETE FROM passes WHERE id=1`)
	var n int
	d.SQL.QueryRow(`SELECT count(*) FROM positions`).Scan(&n)
	if n != 0 {
		t.Fatalf("cascade failed: %d", n)
	}
}

func TestReopenKeepsDataAndNoRemigration(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.db")
	d, _ := Open(p)
	d.SQL.Exec(`INSERT INTO passes(id, hex) VALUES (7, 'x')`)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	d.SQL.QueryRow(`SELECT count(*) FROM passes`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows %d", n)
	}
}

func TestMigrationFromOlderVersion(t *testing.T) {
	// Simulate a future build with one more migration applied to a current database.
	p := filepath.Join(t.TempDir(), "a.db")
	d, _ := Open(p)
	d.Close()
	saved := migrations
	defer func() { migrations = saved }()
	migrations = append(append([]string{}, saved...), `ALTER TABLE passes ADD COLUMN extra TEXT`)
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	if _, err := d.SQL.Exec(`INSERT INTO passes(hex, extra) VALUES ('abc123', 'e')`); err != nil {
		t.Fatal(err)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.db")
	d, _ := Open(p)
	d.SQL.Exec(`PRAGMA user_version = 99`)
	d.Close()
	if _, err := Open(p); err == nil || !strings.Contains(err.Error(), "newer program version") {
		t.Fatalf("err %v", err)
	}
}

func undoV7(t *testing.T, d *DB) {
	t.Helper()
	for _, q := range []string{
		`ALTER TABLE alarms DROP COLUMN callsign`, `ALTER TABLE alarms DROP COLUMN registration`,
		`ALTER TABLE alarms DROP COLUMN einsatz`, `ALTER TABLE alarms DROP COLUMN einsatz_grund`,
		`DROP INDEX passes_hex_ts`, `CREATE INDEX passes_hex ON passes(hex)`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

func TestMigrationV3ToV4AddsSources(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v3.db")
	d := openAt(t, p, 7)
	undoV7(t, d)
	for _, q := range []string{`DROP INDEX passes_einsatz`, `ALTER TABLE passes DROP COLUMN einsatz`,
		`ALTER TABLE passes DROP COLUMN einsatz_grund`, `DROP TABLE meta`, `ALTER TABLE passes DROP COLUMN sources`, `DROP TABLE metrics`} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	d.SQL.Exec(`PRAGMA user_version = 3`)
	d.SQL.Exec(`INSERT INTO passes(hex) VALUES ('abc123')`)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	var s string
	if err := d.SQL.QueryRow(`SELECT COALESCE(sources,'') FROM passes WHERE hex='abc123'`).Scan(&s); err != nil || s != "" {
		t.Fatalf("sources: %q %v", s, err)
	}
}
