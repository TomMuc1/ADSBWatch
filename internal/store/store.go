// Package store is the SQLite database (SPEC 8): WAL, foreign keys, versioned schema.
// Timestamps are UTC Unix milliseconds.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // pure-Go driver, registers "sqlite"

	"adsbwatch/internal/i18n"
)

// DB wraps the SQLite handle.
type DB struct {
	SQL  *sql.DB
	Path string
}

// migrations[i] upgrades the schema from version i to i+1. Never edit released entries.
var migrations = []string{
	// v1: SPEC 8
	`CREATE TABLE passes(
  id INTEGER PRIMARY KEY, hex TEXT NOT NULL, callsign TEXT, registration TEXT,
  type_code TEXT, type_desc TEXT, operator TEXT, category TEXT,
  first_ts INTEGER, last_ts INTEGER, zone_enter_ts INTEGER, zone_leave_ts INTEGER,
  min_dist_m REAL, min_height_m REAL, max_height_m REAL,
  emergency INTEGER DEFAULT 0, squawks TEXT, alarm_sent INTEGER DEFAULT 0, position_count INTEGER
);
CREATE TABLE positions(
  pass_id INTEGER NOT NULL REFERENCES passes(id) ON DELETE CASCADE, ts INTEGER NOT NULL,
  lat REAL, lon REAL, alt_baro_ft INTEGER, alt_geom_ft INTEGER, height_m REAL, height_src TEXT,
  dist_m REAL, gs_kt REAL, track REAL, vrate_fpm INTEGER, squawk TEXT, rssi REAL, src TEXT,
  PRIMARY KEY(pass_id, ts)
);
CREATE TABLE alarms(id INTEGER PRIMARY KEY, pass_id INTEGER, rule_name TEXT, ts INTEGER, recipients TEXT, status TEXT, error TEXT);
CREATE TABLE events(id INTEGER PRIMARY KEY, ts INTEGER, level TEXT, message TEXT);
CREATE INDEX passes_first_ts ON passes(first_ts);
CREATE INDEX passes_hex ON passes(hex);
CREATE INDEX passes_callsign ON passes(callsign);
CREATE INDEX passes_registration ON passes(registration);
CREATE INDEX passes_min_dist_m ON passes(min_dist_m);
CREATE INDEX passes_min_height_m ON passes(min_height_m);`,
	// v2: alarm log details (aircraft, hex, attempt, time of the trigger) and lookup indexes
	`ALTER TABLE alarms ADD COLUMN aircraft TEXT;
ALTER TABLE alarms ADD COLUMN hex TEXT;
ALTER TABLE alarms ADD COLUMN attempt INTEGER;
ALTER TABLE alarms ADD COLUMN trigger_ts INTEGER;
CREATE INDEX alarms_pass_id ON alarms(pass_id);
CREATE INDEX alarms_ts ON alarms(ts);`,
	// v3: near-house height lookup (K5)
	`CREATE INDEX positions_pass_dist ON positions(pass_id, dist_m);`,
	// v4: sources seen during a pass (K6): "ADS-B, MLAT, TIS-B"
	`ALTER TABLE passes ADD COLUMN sources TEXT;`,
	// v5: mission (K7-7): code mil/mil?/gov/gov? and reason; meta holds the rule version
	`ALTER TABLE passes ADD COLUMN einsatz TEXT;
ALTER TABLE passes ADD COLUMN einsatz_grund TEXT;
CREATE INDEX passes_einsatz ON passes(einsatz);
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT);`,
	// v6: reception values. res is the length of a record in seconds, ts its start; data
	// is the encoding of metrics.Values.
	`CREATE TABLE metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID;`,
	// v7: what was known about the aircraft when the alarm fired (einsatz is NULL only in
	// older rows); the index by hex and time serves "first seen" in the statistics
	`ALTER TABLE alarms ADD COLUMN callsign TEXT;
ALTER TABLE alarms ADD COLUMN registration TEXT;
ALTER TABLE alarms ADD COLUMN einsatz TEXT;
ALTER TABLE alarms ADD COLUMN einsatz_grund TEXT;
DROP INDEX passes_hex;
CREATE INDEX passes_hex_ts ON passes(hex, first_ts);`,
}

// SchemaVersion is the schema version this build creates and expects.
func SchemaVersion() int { return len(migrations) }

// Open opens (and creates) the database at path, enables WAL and foreign keys and
// migrates the schema. A database written by a newer version is refused.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, i18n.E("err.db.dir_unavailable", "error", err)
	}
	// Properties are set per connection through the DSN, so every pooled connection has them.
	dsn := "file:" + (&urlPath{path}).String() +
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d := &DB{SQL: sdb, Path: path}
	if err := d.migrate(); err != nil {
		sdb.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		sdb.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the database (flushes the WAL).
func (d *DB) Close() error { return d.SQL.Close() }

// Version returns the stored schema version.
func (d *DB) Version() (int, error) {
	var v int
	err := d.SQL.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

func (d *DB) migrate() error {
	v, err := d.Version()
	if err != nil {
		return i18n.E("err.db.unreadable", "error", err.Error())
	}
	if v > len(migrations) {
		return i18n.E("err.db.newer", "schema", v, "known", len(migrations))
	}
	for ; v < len(migrations); v++ {
		tx, err := d.SQL.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v]); err != nil {
			tx.Rollback()
			return i18n.E("err.db.migration", "schema", v+1, "error", err.Error())
		}
		// PRAGMA does not accept bound parameters; v+1 is an int, so formatting is safe.
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// CheckWritable reports (in German) whether a database file could be created or used at path.
// It never creates the database itself; it probes with a temporary file in the folder.
func CheckWritable(path string) error {
	if !filepath.IsAbs(path) {
		return i18n.E("err.db.path_abs")
	}
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		return i18n.E("err.db.path_is_dir")
	}
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return i18n.E("err.db.dir_missing", "dir", dir)
	case err != nil:
		return i18n.E("err.db.dir_unreadable", "dir", dir, "error", err.Error())
	case !fi.IsDir():
		return i18n.E("err.db.not_a_dir", "dir", dir)
	}
	f, err := os.CreateTemp(dir, ".adsbwatch-write-test-*")
	if err != nil {
		return i18n.E("err.db.dir_not_writable", "dir", dir, "error", err.Error())
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return nil
}

// urlPath escapes characters that have a meaning in a SQLite file: URI.
type urlPath struct{ p string }

func (u *urlPath) String() string {
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	return r.Replace(u.p)
}
