// Package store is the SQLite database (SPEC 8): WAL, foreign keys, versioned schema.
// Timestamps are UTC Unix milliseconds.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/sqlitedrv" // registers "sqlite", too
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
	// Logf reports damaged track blocks, each once (badBlocks: row ids of tracks); optional.
	Logf      func(format string, args ...any)
	badBlocks sync.Map
	// packing: startPack is running; packDiffers: the tracks of 1.x had one that did not read back
	// equal (packtracks.go).
	packing, packDiffers atomic.Bool
	names                nameState // names.go
	tracksRun            progress  // packing the tracks
	missionsRun          progress  // evaluating the missions again
	// damaged says that a check has found damage: the file is not compacted then; nil = never.
	damaged func() bool
	// copies are being made (CopyTo): the file is not compacted meanwhile.
	copies atomic.Int32
	// ending ends with the service and stops compacting; nil = never.
	ending context.Context
}

// vacuum compacts the file; done is false if the service ended meanwhile, which leaves the file as it was.
// SQLite can be stopped while it builds the compacted copy, but not while it writes that back: the service unit
// has the time for it (TimeoutStopSec).
func (d *DB) vacuum() (done bool, err error) {
	compacting.Add(1)
	defer compacting.Add(-1)
	ctx := d.ending
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := d.SQL.ExecContext(ctx, `VACUUM`); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("VACUUM: %v", err)
	}
	// The log is as large as the database now.
	_, err = d.SQL.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return true, err
}

var compacting atomic.Int32

// Compacting reports whether a database is being compacted. It takes twice its room for that time, which is soon
// free again.
func Compacting() bool { return compacting.Load() > 0 }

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
	// v9: time actually spent inside the zone (sum of the stretches inside, ms). NULL in
	// passes of older versions: the statistics use zone_leave_ts - zone_enter_ts there.
	`ALTER TABLE passes ADD COLUMN zone_inside_ms INTEGER;`,
	// v10: the index of the old near-house lookup goes; the alarm list is searched by the
	// trigger time, the passes still open at start are found through a small partial index;
	// h<N>_m is the lowest flight altitude of a pass within N km of the house (empty until
	// filled).
	`DROP INDEX IF EXISTS positions_pass_dist;
CREATE INDEX alarms_trigger ON alarms(COALESCE(trigger_ts, ts));
CREATE INDEX passes_open ON passes(id) WHERE zone_leave_ts IS NULL;
ALTER TABLE passes ADD COLUMN h1_m REAL;
ALTER TABLE passes ADD COLUMN h2_m REAL;
ALTER TABLE passes ADD COLUMN h5_m REAL;
ALTER TABLE passes ADD COLUMN h10_m REAL;
ALTER TABLE passes ADD COLUMN h20_m REAL;
ALTER TABLE passes ADD COLUMN h50_m REAL;
ALTER TABLE passes ADD COLUMN h100_m REAL;
ALTER TABLE passes ADD COLUMN h200_m REAL;`,
	// v11: tracks in packed blocks (trackblock.go), ts is the time of the first position. The
	// table positions is dropped once its rows are packed (packtracks.go).
	`CREATE TABLE tracks(id INTEGER PRIMARY KEY, pass_id INTEGER NOT NULL REFERENCES passes(id) ON DELETE CASCADE,
ts INTEGER NOT NULL, data BLOB NOT NULL);
CREATE UNIQUE INDEX tracks_pass_ts ON tracks(pass_id, ts);`,
	// v12: the few emergencies are found without reading every pass. The search must say
	// "emergency = 1" literally for SQLite to use the index.
	`CREATE INDEX passes_emergency ON passes(first_ts) WHERE emergency = 1;`,
	// v13: small tables with the different names of the overflights (names.go) and what the
	// statistics need packed per day (passdays.go), kept current by triggers. The rows of older
	// versions are taken in afterwards, in the background: pass_dirty names their days.
	`CREATE TABLE hexes(id INTEGER PRIMARY KEY, hex TEXT NOT NULL UNIQUE, first_ts INTEGER, known INTEGER NOT NULL DEFAULT 0);
CREATE TABLE callsigns(value TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE registrations(value TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE types(id INTEGER PRIMARY KEY, value TEXT NOT NULL UNIQUE);
CREATE TABLE type_hexes(type INTEGER, hex INTEGER, PRIMARY KEY(type, hex)) WITHOUT ROWID;
CREATE TABLE pass_days(day INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE pass_sums(day INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE pass_dirty(day INTEGER PRIMARY KEY);
CREATE TRIGGER passes_added AFTER INSERT ON passes BEGIN
  INSERT INTO hexes(hex, first_ts) VALUES (new.hex, new.first_ts) ON CONFLICT(hex) DO UPDATE SET first_ts = excluded.first_ts
    WHERE excluded.first_ts < COALESCE(hexes.first_ts, excluded.first_ts + 1);
  UPDATE hexes SET known = known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''))
    WHERE hex = new.hex AND known <> known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''));
  INSERT OR IGNORE INTO callsigns SELECT new.callsign WHERE new.callsign IS NOT NULL;
  INSERT OR IGNORE INTO registrations SELECT new.registration WHERE new.registration IS NOT NULL;
  INSERT OR IGNORE INTO types(value) VALUES (COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,''));
  INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM types t, hexes h
    WHERE t.value = COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,'') AND h.hex = new.hex;
  INSERT OR IGNORE INTO pass_dirty SELECT new.first_ts/86400000 WHERE new.first_ts IS NOT NULL;
END;
CREATE TRIGGER passes_named AFTER UPDATE OF callsign, registration, type_code, type_desc, operator ON passes
WHEN old.operator IS NOT new.operator OR old.callsign IS NOT new.callsign OR old.registration IS NOT new.registration OR old.type_code IS NOT new.type_code
  OR old.type_desc IS NOT new.type_desc BEGIN
  UPDATE hexes SET known = known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''))
    WHERE hex = new.hex AND known <> known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''));
  INSERT OR IGNORE INTO callsigns SELECT new.callsign WHERE new.callsign IS NOT NULL;
  INSERT OR IGNORE INTO registrations SELECT new.registration WHERE new.registration IS NOT NULL;
  INSERT OR IGNORE INTO types(value) VALUES (COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,''));
  INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM types t, hexes h
    WHERE t.value = COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,'') AND h.hex = new.hex;
END;
CREATE TRIGGER passes_moved AFTER UPDATE OF hex, first_ts ON passes
WHEN old.hex IS NOT new.hex OR old.first_ts IS NOT new.first_ts BEGIN
  INSERT INTO hexes(hex, first_ts) VALUES (new.hex, new.first_ts) ON CONFLICT(hex) DO UPDATE
    SET first_ts = (SELECT MIN(first_ts) FROM passes WHERE hex = new.hex);
  UPDATE hexes SET known = known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''))
    WHERE hex = new.hex AND known <> known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''));
  UPDATE hexes SET first_ts = (SELECT MIN(first_ts) FROM passes WHERE hex = old.hex) WHERE hex = old.hex AND old.hex IS NOT new.hex;
  INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM types t, hexes h
    WHERE t.value = COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,'') AND h.hex = new.hex;
END;
CREATE TRIGGER passes_changed AFTER UPDATE OF hex, first_ts, zone_enter_ts, zone_leave_ts, zone_inside_ms, min_dist_m,
  min_height_m, emergency, einsatz, type_code, type_desc, operator ON passes
WHEN old.hex IS NOT new.hex OR old.first_ts IS NOT new.first_ts OR old.zone_enter_ts IS NOT new.zone_enter_ts
  OR old.zone_leave_ts IS NOT new.zone_leave_ts OR old.zone_inside_ms IS NOT new.zone_inside_ms
  OR old.min_dist_m IS NOT new.min_dist_m OR old.min_height_m IS NOT new.min_height_m OR old.emergency IS NOT new.emergency
  OR old.einsatz IS NOT new.einsatz OR old.type_code IS NOT new.type_code OR old.type_desc IS NOT new.type_desc
  OR old.operator IS NOT new.operator BEGIN
  INSERT OR IGNORE INTO pass_dirty SELECT old.first_ts/86400000 WHERE old.first_ts IS NOT NULL;
  INSERT OR IGNORE INTO pass_dirty SELECT new.first_ts/86400000 WHERE new.first_ts IS NOT NULL;
END;
CREATE TRIGGER passes_removed AFTER DELETE ON passes BEGIN
  UPDATE hexes SET first_ts = (SELECT MIN(first_ts) FROM passes WHERE hex = old.hex) WHERE hex = old.hex;
  INSERT OR IGNORE INTO pass_dirty SELECT old.first_ts/86400000 WHERE old.first_ts IS NOT NULL;
END;
WITH RECURSIVE d(day) AS (SELECT (SELECT MIN(first_ts) FROM passes)/86400000
  UNION ALL SELECT (SELECT MIN(first_ts) FROM passes WHERE first_ts >= (day+1)*86400000)/86400000 FROM d WHERE day IS NOT NULL)
INSERT INTO pass_dirty SELECT day FROM d WHERE day IS NOT NULL;`,
	// v14: the dense form of the tracks (densetrack.go), which older versions cannot read. The blocks
	// there are get it afterwards, in the background (densepack.go).
	`INSERT OR REPLACE INTO meta(key, value) VALUES ('tracks_dense', '0'), ('tracks_dense_done', '0');`,
	// v15: callsigns get numbers, which never change, and every day a list of the types and callsigns
	// of its overflights (passlists.go). A changed callsign makes the packed day invalid, too. The
	// days packed before stay valid and get their list afterwards, in the background.
	`DROP TRIGGER passes_added;
DROP TRIGGER passes_named;
DROP TRIGGER passes_changed;
ALTER TABLE callsigns RENAME TO callsigns_old;
CREATE TABLE callsigns(id INTEGER PRIMARY KEY, value TEXT NOT NULL UNIQUE);
INSERT INTO callsigns(value) SELECT value FROM callsigns_old ORDER BY value;
DROP TABLE callsigns_old;
CREATE TABLE pass_lists(day INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TRIGGER passes_added AFTER INSERT ON passes BEGIN
  INSERT INTO hexes(hex, first_ts) VALUES (new.hex, new.first_ts) ON CONFLICT(hex) DO UPDATE SET first_ts = excluded.first_ts
    WHERE excluded.first_ts < COALESCE(hexes.first_ts, excluded.first_ts + 1);
  UPDATE hexes SET known = known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''))
    WHERE hex = new.hex AND known <> known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''));
  INSERT OR IGNORE INTO callsigns(value) SELECT new.callsign WHERE new.callsign IS NOT NULL;
  INSERT OR IGNORE INTO registrations SELECT new.registration WHERE new.registration IS NOT NULL;
  INSERT OR IGNORE INTO types(value) VALUES (COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,''));
  INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM types t, hexes h
    WHERE t.value = COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,'') AND h.hex = new.hex;
  INSERT OR IGNORE INTO pass_dirty SELECT new.first_ts/86400000 WHERE new.first_ts IS NOT NULL;
END;
CREATE TRIGGER passes_named AFTER UPDATE OF callsign, registration, type_code, type_desc, operator ON passes
WHEN old.operator IS NOT new.operator OR old.callsign IS NOT new.callsign OR old.registration IS NOT new.registration OR old.type_code IS NOT new.type_code
  OR old.type_desc IS NOT new.type_desc BEGIN
  UPDATE hexes SET known = known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''))
    WHERE hex = new.hex AND known <> known | ((COALESCE(new.registration,'') <> '') + 2 * (COALESCE(new.operator,'') <> ''));
  INSERT OR IGNORE INTO callsigns(value) SELECT new.callsign WHERE new.callsign IS NOT NULL;
  INSERT OR IGNORE INTO registrations SELECT new.registration WHERE new.registration IS NOT NULL;
  INSERT OR IGNORE INTO types(value) VALUES (COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,''));
  INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM types t, hexes h
    WHERE t.value = COALESCE(new.type_code,'') || char(31) || COALESCE(new.type_desc,'') AND h.hex = new.hex;
END;
CREATE TRIGGER passes_changed AFTER UPDATE OF hex, callsign, first_ts, zone_enter_ts, zone_leave_ts, zone_inside_ms, min_dist_m,
  min_height_m, emergency, einsatz, type_code, type_desc, operator ON passes
WHEN old.hex IS NOT new.hex OR old.callsign IS NOT new.callsign OR old.first_ts IS NOT new.first_ts OR old.zone_enter_ts IS NOT new.zone_enter_ts
  OR old.zone_leave_ts IS NOT new.zone_leave_ts OR old.zone_inside_ms IS NOT new.zone_inside_ms
  OR old.min_dist_m IS NOT new.min_dist_m OR old.min_height_m IS NOT new.min_height_m OR old.emergency IS NOT new.emergency
  OR old.einsatz IS NOT new.einsatz OR old.type_code IS NOT new.type_code OR old.type_desc IS NOT new.type_desc
  OR old.operator IS NOT new.operator BEGIN
  INSERT OR IGNORE INTO pass_dirty SELECT old.first_ts/86400000 WHERE old.first_ts IS NOT NULL;
  INSERT OR IGNORE INTO pass_dirty SELECT new.first_ts/86400000 WHERE new.first_ts IS NOT NULL;
END;`,
	// v16: the days packed by the test versions of 2.0 name the types by their description (statType): they are
	// packed again.
	`INSERT OR IGNORE INTO pass_dirty SELECT day FROM pass_days;`,
	// v17: the number of overflights (metaCount) is kept, as counting millions takes many seconds. The step
	// fillCount writes it first; until then the triggers find nothing to change.
	`CREATE TRIGGER passes_counted AFTER INSERT ON passes BEGIN
  UPDATE meta SET value = value + 1 WHERE key = 'pass_count';
END;
CREATE TRIGGER passes_uncounted AFTER DELETE ON passes BEGIN
  UPDATE meta SET value = value - 1 WHERE key = 'pass_count';
END;`,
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
	// The tables of v1 to v3 but events are dropped once their rows are converted (convert.go).
	`CREATE TABLE slots(ts INTEGER PRIMARY KEY, messages INTEGER NOT NULL, minutes INTEGER NOT NULL,
pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL, range_m REAL NOT NULL, range_ts INTEGER NOT NULL,
b0 INTEGER NOT NULL, b1 INTEGER NOT NULL, b2 INTEGER NOT NULL, b3 INTEGER NOT NULL, b4 INTEGER NOT NULL,
b5 INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE slot_hex(ts INTEGER, hex INTEGER, grp INTEGER NOT NULL, PRIMARY KEY(ts, hex)) WITHOUT ROWID;`,
	// v4: the core of version 2 (SPEC 8, internal/figures). ts is the start in UTC
	// seconds, span_s the length (3600, 60, or a whole day for converted old days), old = 1
	// for rows converted from the tables of version 1.x. min_mask has one bit per minute,
	// minute 0 in the lowest bit of the first byte. hist and dir_hist hold only occupied
	// bins, vals sum, count, min and max per metrics.Key (figures.EncodeVals). NULL = not
	// known (old rows: dir_hist, single_*). q60_ac holds the aircraft of the hour in one block
	// (figures.EncodeAc). q1 is kept for 31 days, q60 and q60_ac forever.
	// All are rowid tables (ts is the rowid): their rows of several KB would spill to
	// an overflow page each in a WITHOUT ROWID table.
	//
	// qd: figures per calendar day of the time zone of the settings, formed from q60 and
	// q60_ac. day is the start of the day in UTC seconds, span_s its length, minutes
	// the number of minutes counted (no min_mask). The columns from hist to vals are as in q60;
	// ac_* count the aircraft of the day by best group; *_min, *_max and *_n are the smallest
	// and largest hourly value of each derived curve (messages, ADS-B and MLAT positions,
	// messages per aircraft, largest and median range) and the number of hours that had one.
	// row_count is the number of rows of q60 that gave figures, first_new the start of the first one
	// of version 2 (NULL = none). qd_ac holds the aircraft of the day with their best group in one block.
	`CREATE TABLE q60(ts INTEGER PRIMARY KEY, span_s INTEGER NOT NULL, old INTEGER NOT NULL,
min_mask BLOB, messages INTEGER NOT NULL, pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL,
hist BLOB, range_max_m REAL, range_max_ts INTEGER, dir_hist BLOB, single_msg INTEGER, single_pos INTEGER,
vals BLOB);
CREATE TABLE q60_ac(ts INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE q1(ts INTEGER PRIMARY KEY, span_s INTEGER NOT NULL, old INTEGER NOT NULL,
min_mask BLOB, messages INTEGER NOT NULL, pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL,
hist BLOB, range_max_m REAL, range_max_ts INTEGER, vals BLOB);
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT) WITHOUT ROWID;
CREATE TABLE qd(day INTEGER PRIMARY KEY, span_s INTEGER NOT NULL, old INTEGER NOT NULL,
minutes INTEGER NOT NULL, messages INTEGER NOT NULL, pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL,
hist BLOB, range_max_m REAL, range_max_ts INTEGER, dir_hist BLOB, single_msg INTEGER, single_pos INTEGER,
vals BLOB, ac_adsb INTEGER NOT NULL, ac_mlat INTEGER NOT NULL, ac_nopos INTEGER NOT NULL,
msgs_min REAL, msgs_max REAL, pos_adsb_min REAL, pos_adsb_max REAL, pos_mlat_min REAL, pos_mlat_max REAL,
per_ac_min REAL, per_ac_max REAL, range_max_min REAL, range_max_max REAL, range_med_min REAL, range_med_max REAL,
msgs_n INTEGER, pos_adsb_n INTEGER, pos_mlat_n INTEGER, per_ac_n INTEGER, range_max_n INTEGER, range_med_n INTEGER,
row_count INTEGER, first_new INTEGER);
CREATE TABLE qd_ac(day INTEGER PRIMARY KEY, data BLOB NOT NULL);`,
	// v5: the smallest and largest value of a minute per curve for each hour that has its rows
	// in q1 (hourext.go), kept as long as these.
	`CREATE TABLE q1_ext(ts INTEGER PRIMARY KEY, data BLOB NOT NULL);`,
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
	if err := d.loadNames(); err != nil {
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
	if err := sqlitedrv.CheckRoom(path); err != nil {
		return nil, err
	}
	// Properties are set per connection through the DSN, so every pooled connection has them.
	dsn := "file:" + sqlitedrv.EscapePath(path) +
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)" +
		// The writer moves the WAL into the file in the background (checkpoint); SQLite would do it within a
		// write for which a page may be waiting, and only does so here if the WAL gets far too long.
		"&_pragma=wal_autocheckpoint(40000)&_pragma=journal_size_limit(0)"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d := &DB{SQL: sdb, Path: path}
	d.names.stop = make(chan struct{})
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

// checkpointAt is the size of the WAL from which checkpoint works. The indexes for the search write
// pages all over the file, many of them hour after hour: seldom is less writing.
const checkpointAt = 16 << 20

// checkpoint moves the WAL into the file if it is long enough. Reading and writing go on meanwhile.
func (d *DB) checkpoint() error {
	if n, ok := FileSize(d.Path + "-wal"); !ok || n < checkpointAt {
		return nil
	}
	_, err := d.SQL.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	return err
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
					// Later steps need the move (schema 9 adds a column the program uses);
					// without it the database is unusable. The error names metrics.db.
					err = i18n.E("err.db.in_file", "name", filepath.Base(MetricsPath(d.Path)), "error", err.Error())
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
