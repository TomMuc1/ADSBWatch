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
	// MoveErr is set while the reception values and system events of an overflight database
	// of schema 7 could not be moved to metrics.db yet (see Open); Moved counts the rows the
	// last move copied.
	MoveErr error
	Moved   int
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
	// v8: reception values and system events live in metrics.db. The tables are dropped only
	// after their rows were copied there: moveOut runs right before this step (moveStep).
	`DROP TABLE metrics;
DROP TABLE events;`,
}

// moveStep is the index in migrations of the step that moves the reception values and the
// system events to metrics.db (schema 8, see moveOut).
const moveStep = 7

// metricsMigrations[i] upgrades metrics.db from version i to i+1. Never edit released entries.
var metricsMigrations = []string{
	// v1: the tables as they were in schema 7 of adsbwatch.db, events with an index by time
	`CREATE TABLE metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID;
CREATE TABLE events(id INTEGER PRIMARY KEY, ts INTEGER, level TEXT, message TEXT);
CREATE INDEX events_ts ON events(ts);`,
	// v2: figures per calendar day (internal/daily). date is JJJJ-MM-TT in the time zone of
	// the settings. ac_* count the aircraft by best group (0 no position, 1 MLAT, 2 ADS-B),
	// b0..b5 the ADS-B positions by distance band. day_hex holds each aircraft of a day once:
	// hex as a number (bit 24 = not an ICAO address), grp as in ac_*; never renumbered.
	`CREATE TABLE days(date TEXT PRIMARY KEY, messages INTEGER NOT NULL, minutes INTEGER NOT NULL,
pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL,
ac_nopos INTEGER NOT NULL, ac_mlat INTEGER NOT NULL, ac_adsb INTEGER NOT NULL, range_m REAL NOT NULL,
b0 INTEGER NOT NULL, b1 INTEGER NOT NULL, b2 INTEGER NOT NULL, b3 INTEGER NOT NULL, b4 INTEGER NOT NULL,
b5 INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE day_hex(date TEXT, hex INTEGER, grp INTEGER NOT NULL, PRIMARY KEY(date, hex)) WITHOUT ROWID;`,
	// v3: figures per slot of 5 minutes, counted like the days. ts is the start in UTC seconds,
	// range_ts the time of the position of range_m. slot_hex holds each aircraft of a slot once.
	// Kept for 31 days (compactMetrics); days and day_hex stay.
	`CREATE TABLE slots(ts INTEGER PRIMARY KEY, messages INTEGER NOT NULL, minutes INTEGER NOT NULL,
pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL, range_m REAL NOT NULL, range_ts INTEGER NOT NULL,
b0 INTEGER NOT NULL, b1 INTEGER NOT NULL, b2 INTEGER NOT NULL, b3 INTEGER NOT NULL, b4 INTEGER NOT NULL,
b5 INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE slot_hex(ts INTEGER, hex INTEGER, grp INTEGER NOT NULL, PRIMARY KEY(ts, hex)) WITHOUT ROWID;`,
}

// SchemaVersion is the schema version this build creates and expects.
func SchemaVersion() int { return len(migrations) }

// MetricsSchemaVersion is the version of metrics.db this build creates and expects.
func MetricsSchemaVersion() int { return len(metricsMigrations) }

// MetricsFileName is the name of the file with the reception values and system events.
const MetricsFileName = "metrics.db"

// MetricsPath is the metrics.db that belongs to the overflight database at dbPath: always
// in the same folder. Should the overflight database itself be called metrics.db, the
// values go to metrics-values.db, so that the two never share a file.
func MetricsPath(dbPath string) string {
	dir := filepath.Dir(dbPath)
	if filepath.Base(dbPath) == MetricsFileName {
		return filepath.Join(dir, "metrics-values.db")
	}
	return filepath.Join(dir, MetricsFileName)
}

// Open opens (and creates) the overflight database at path, enables WAL and foreign keys and
// migrates the schema. A database written by a newer version is refused. A database of
// schema 7 or older hands its reception values and system events over to metrics.db first
// (see moveOut); if metrics.db cannot take them, the database stays at schema 7, which
// serves everything that is left in it, MoveErr says why, and the writer tries again.
func Open(path string) (*DB, error) {
	d, err := openFile(path)
	if err != nil {
		return nil, err
	}
	if err := d.migrate(migrations, d.moveOut); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// OpenMetrics opens (and creates) metrics.db at path, like Open.
func OpenMetrics(path string) (*DB, error) {
	d, err := openFile(path)
	if err != nil {
		return nil, err
	}
	if err := d.migrate(metricsMigrations, nil); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func openFile(path string) (*DB, error) {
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
	// Without a query nothing has touched the file yet; the migration below does.
	if _, err := d.Version(); err != nil {
		sdb.Close()
		return nil, i18n.E("err.db.unreadable", "error", err.Error())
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

// migrate applies the steps of list the database does not have yet. For the overflight
// database, move runs before step moveStep; if it fails, migrate stops there (see Open).
func (d *DB) migrate(list []string, move func(m *DB) error) error {
	v, err := d.Version()
	if err != nil {
		return i18n.E("err.db.unreadable", "error", err.Error())
	}
	if v > len(list) {
		return i18n.E("err.db.newer", "schema", v, "known", len(list))
	}
	for ; v < len(list); v++ {
		if move != nil && v == moveStep {
			if err := move(nil); err != nil {
				if len(list) > moveStep+1 {
					// Later steps may need the move; without it the database is unusable.
					return i18n.E("err.db.migration", "schema", v+1, "error", err.Error())
				}
				d.MoveErr = err
				return nil
			}
		}
		tx, err := d.SQL.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(list[v]); err != nil {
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
	d.MoveErr = nil
	return nil
}

// FinishMove completes a move that failed when the database was opened (MoveErr): it copies
// to m (nil = open metrics.db itself) and then upgrades the schema.
func (d *DB) FinishMove(m *DB) error {
	if d.MoveErr == nil {
		return nil
	}
	if err := d.moveOut(m); err != nil {
		d.MoveErr = err
		return err
	}
	return d.migrate(migrations, nil)
}

// urlPath escapes characters that have a meaning in a SQLite file: URI.
type urlPath struct{ p string }

func (u *urlPath) String() string {
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	return r.Replace(u.p)
}
