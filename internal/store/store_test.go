package store

import (
	"database/sql"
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
	if idx != 10 { // v1: 6, v5: passes_einsatz, v10: passes_open, v12: passes_emergency, v13: passes_near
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
	const ins = `INSERT INTO tracks(pass_id, ts, data) VALUES (?, 1, x'00')`
	if _, err := d.SQL.Exec(ins, 99); err == nil {
		t.Fatal("track without pass must be rejected")
	}
	d.SQL.Exec(`INSERT INTO passes(id, hex) VALUES (1, 'abc123')`)
	if _, err := d.SQL.Exec(ins, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(ins, 1); err == nil {
		t.Fatal("duplicate (pass_id, ts) must be rejected")
	}
	d.SQL.Exec(`DELETE FROM passes WHERE id=1`)
	if n := blocks(t, d); n != 0 {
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

// Schema 8 (release 1.14) to 9: the new column zone_inside_ms is empty in old passes,
// which keep all their values; the statistics fall back to leave - enter for them.
func TestMigrationV8ToV9AddsZoneInside(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v8.db")
	d := openAt(t, p, 8)
	if _, err := d.SQL.Exec(`INSERT INTO passes(id, hex, callsign, first_ts, last_ts, zone_enter_ts, zone_leave_ts, min_dist_m)
		VALUES (1, 'abc123', 'DLH1', 1000, 9000, 2000, 7000, 500)`); err != nil {
		t.Fatal(err)
	}
	d.SQL.Exec(`INSERT INTO positions(pass_id, ts, lat, lon) VALUES (1, 2000, 50, 8)`)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	var cs string
	var enter, leave int64
	var inside sql.NullInt64
	if err := d.SQL.QueryRow(`SELECT callsign, zone_enter_ts, zone_leave_ts, zone_inside_ms FROM passes WHERE id=1`).
		Scan(&cs, &enter, &leave, &inside); err != nil {
		t.Fatal(err)
	}
	if cs != "DLH1" || enter != 2000 || leave != 7000 || inside.Valid {
		t.Fatalf("row: %s %d %d %v", cs, enter, leave, inside)
	}
	if count(t, d, `SELECT count(*) FROM positions`) != 1 {
		t.Fatal("positions lost")
	}
}

// Schema 9 to 10: the index of the old lookup goes, the new ones and the eight height columns
// come; passes, positions and alarms stay as they were.
func TestMigrationV9ToV10(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v9.db")
	d := openAt(t, p, 9)
	if count(t, d, `SELECT count(*) FROM sqlite_master WHERE name='positions_pass_dist'`) != 1 {
		t.Fatal("stage 9 lacks positions_pass_dist")
	}
	d.SQL.Exec(`INSERT INTO passes(id, hex, callsign, first_ts, last_ts, zone_leave_ts, min_dist_m) VALUES (1, 'abc123', 'DLH1', 1000, 9000, NULL, 500), (2, 'def456', 'DLH2', 2000, 3000, 3000, 900)`)
	d.SQL.Exec(`INSERT INTO positions(pass_id, ts, lat, lon, dist_m) VALUES (1, 1000, 50, 8, 500), (1, 1001, 50, 8, 600)`)
	d.SQL.Exec(`INSERT INTO alarms(pass_id, rule_name, ts, trigger_ts) VALUES (1, 'r', 1500, 1400), (NULL, 'r', 1600, NULL)`)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || v < 10 {
		t.Fatalf("version %d", v)
	}
	if count(t, d, `SELECT count(*) FROM sqlite_master WHERE name='positions_pass_dist'`) != 0 {
		t.Error("positions_pass_dist still there")
	}
	if count(t, d, `SELECT count(*) FROM sqlite_master WHERE name IN ('alarms_trigger','passes_open')`) != 2 {
		t.Error("new indexes missing")
	}
	if count(t, d, `SELECT count(*) FROM passes`) != 2 || count(t, d, `SELECT count(*) FROM positions`) != 2 || count(t, d, `SELECT count(*) FROM alarms`) != 2 {
		t.Fatal("rows lost")
	}
	var cs string
	var dist float64
	var h1, h200 sql.NullFloat64
	if err := d.SQL.QueryRow(`SELECT callsign, min_dist_m, h1_m, h200_m FROM passes WHERE id=1`).Scan(&cs, &dist, &h1, &h200); err != nil ||
		cs != "DLH1" || dist != 500 || h1.Valid || h200.Valid {
		t.Fatalf("pass: %s %v %v %v %v", cs, dist, h1, h200, err)
	}
	for _, c := range []string{"h1_m", "h2_m", "h5_m", "h10_m", "h20_m", "h50_m", "h100_m", "h200_m"} {
		if _, err := d.SQL.Exec(`UPDATE passes SET ` + c + ` = 100 WHERE id = 2`); err != nil {
			t.Error(c, err)
		}
	}
}

// Schema 11 to 12: the index of the emergencies comes, passes and tracks stay as they were.
func TestMigrationV11ToV12(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v11.db")
	d := openAt(t, p, 11)
	for _, q := range []string{
		`INSERT INTO passes(id, hex, callsign, first_ts, emergency) VALUES (1, 'abc123', 'EXA1', 1000, 0), (2, 'def456', 'EXA2', 2000, 1), (3, 'def457', 'EXA3', 3000, NULL)`,
		`INSERT INTO tracks(pass_id, ts, data) VALUES (2, 2000, x'0102')`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || v < 12 {
		t.Fatalf("version %d", v)
	}
	if count(t, d, `SELECT count(*) FROM sqlite_master WHERE name='passes_emergency'`) != 1 {
		t.Error("index missing")
	}
	if count(t, d, `SELECT count(*) FROM passes`) != 3 || count(t, d, `SELECT count(*) FROM tracks WHERE data = x'0102'`) != 1 {
		t.Fatal("rows lost")
	}
	// The old emergency is found, and so is one that becomes an emergency later.
	for want := 1; want <= 2; want++ {
		l, err := d.ListPasses(bg, PassFilter{OnlyEmergency: true}, PassPaging{Desc: true, PerPage: 10})
		if err != nil || l.Total != want || len(l.Passes) != want {
			t.Fatalf("want %d emergencies, got %+v, %v", want, l, err)
		}
		if _, err := d.SQL.Exec(`UPDATE passes SET emergency = 1 WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
	}
}
