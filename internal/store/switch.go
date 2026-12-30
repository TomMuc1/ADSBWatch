package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/swap"
)

// CopyTo writes everything queued, then makes a consistent copy of the open database at dst
// (VACUUM INTO). dst must not exist. The original stays untouched. Needs an open database.
// The copy reads over a connection of its own, so that writing goes on meanwhile; the end of ctx stops it at
// once.
func (w *Writer) CopyTo(ctx context.Context, dst string, now time.Time) error {
	return w.copyFile(ctx, dst, func() *DB { return w.db }, func() error { return w.writeMain(now) })
}

// CopyMetricsTo does for metrics.db what CopyTo does for the overflight database.
func (w *Writer) CopyMetricsTo(ctx context.Context, dst string) error {
	return w.copyFile(ctx, dst, func() *DB { return w.mdb }, w.writeMetrics)
}

func (w *Writer) copyFile(ctx context.Context, dst string, current func() *DB, write func() error) error {
	if _, err := os.Stat(dst); err == nil {
		return i18n.E("err.db.target_exists")
	}
	d, err := func() (*DB, error) {
		w.io.Lock()
		defer w.io.Unlock()
		d := current()
		if d == nil {
			return nil, ErrNoDB
		}
		if err := write(); err != nil {
			return nil, i18n.E("err.db.pending_write", "error", err)
		}
		d.copies.Add(1)
		return d, nil
	}()
	if err != nil {
		return err
	}
	defer d.copies.Add(-1)
	if err := sqlitedrv.Copy(ctx, d.Path, dst); err != nil {
		swap.Remove(dst)
		return i18n.E("err.db.copy", "error", err)
	}
	return os.Chmod(dst, 0o600)
}

// FileInfo describes a possible database file (see Inspect).
type FileInfo struct {
	Exists bool   `json:"exists"`
	Valid  bool   `json:"valid"` // an ADSBWatch database this version can use
	Error  string `json:"error,omitempty"`
	Passes int    `json:"passes"`
	Size   int64  `json:"size_bytes"`
	Schema int    `json:"-"` // schema of an ADSBWatch database
}

// Inspect looks at the file at path read-only (nothing is created, changed or migrated).
func Inspect(path string) FileInfo {
	var fi FileInfo
	st, err := os.Stat(path)
	if err != nil {
		return fi
	}
	fi.Exists, fi.Size = true, st.Size()
	if st.IsDir() {
		fi.Error = i18n.PackKey("err.db.path_is_dir")
		return fi
	}
	sdb, err := sql.Open("sqlite", "file:"+sqlitedrv.EscapePath(path)+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		fi.Error = i18n.Pack(err)
		return fi
	}
	defer sdb.Close()
	var v int
	if err := sdb.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		fi.Error = i18n.PackKey("err.db.not_sqlite")
		return fi
	}
	fi.Schema = v
	switch {
	case v == 0 && st.Size() == 0:
		fi.Valid = true // empty file: will be initialised
		return fi
	case v == 0:
		fi.Error = i18n.PackKey("err.db.not_ours")
		return fi
	case v > SchemaVersion():
		fi.Error = i18n.PackKey("err.db.newer", "schema", v, "known", SchemaVersion())
		return fi
	}
	if err := sdb.QueryRow(`SELECT COUNT(*) FROM passes`).Scan(&fi.Passes); err != nil {
		fi.Error = i18n.PackKey("err.db.not_ours")
		if strings.Contains(err.Error(), "locked") {
			fi.Error = i18n.PackKey("err.db.locked")
		}
		return fi
	}
	if t := missingTable(sdb, migrations[:v]); t != "" {
		fi.Error = i18n.PackKey("err.db.no_table", "table", t)
		return fi
	}
	fi.Valid = true
	return fi
}

// dropped are tables that go some time after the migration, once their rows are converted.
var dropped = map[string]bool{"positions": true, "metrics": true, "events": true, "days": true, "day_hex": true, "slots": true, "slot_hex": true}

// missingTable returns a table that the steps of a schema create and db does not have, "" = none.
func missingTable(db *sql.DB, steps []string) string {
	model, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return ""
	}
	defer model.Close()
	model.SetMaxOpenConns(1) // each connection would have a memory of its own
	for _, s := range steps {
		if _, err := model.Exec(s); err != nil {
			return ""
		}
	}
	rows, err := model.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int
		if rows.Scan(&name) != nil || dropped[name] {
			continue
		}
		if db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n) == nil && n == 0 {
			return name
		}
	}
	return ""
}

// MetricsInfo describes a metrics.db file (see InspectMetrics).
type MetricsInfo struct {
	Exists bool   `json:"exists"`
	Valid  bool   `json:"valid"` // a metrics.db this version can use
	Error  string `json:"error,omitempty"`
	Size   int64  `json:"size_bytes"` // with -wal and -shm
	Since  int64  `json:"since_ts"`   // oldest reception value or event, UTC ms, 0 = none
	Last   int64  `json:"last_ts"`    // newest reception value or event, UTC ms, 0 = none
	Events int    `json:"events"`     // system events
}

// InspectMetrics looks at the metrics.db at path read-only, like Inspect. Values and events
// still waiting in a writer's queue are not included.
func InspectMetrics(path string) MetricsInfo {
	var mi MetricsInfo
	st, err := os.Stat(path)
	if err != nil {
		return mi
	}
	mi.Exists = true
	mi.Size, _ = FileSize(path)
	if st.IsDir() {
		mi.Error = i18n.PackKey("err.db.path_is_dir")
		return mi
	}
	sdb, err := sql.Open("sqlite", "file:"+sqlitedrv.EscapePath(path)+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		mi.Error = i18n.Pack(err)
		return mi
	}
	defer sdb.Close()
	var v int
	if err := sdb.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		mi.Error = i18n.PackKey("err.db.not_sqlite")
		return mi
	}
	switch {
	case v == 0 && st.Size() == 0:
		mi.Valid = true // empty file: will be initialised
		return mi
	case v == 0:
		mi.Error = i18n.PackKey("err.db.not_ours")
		return mi
	case v > MetricsSchemaVersion():
		mi.Error = i18n.PackKey("err.db.newer", "schema", v, "known", MetricsSchemaVersion())
		return mi
	}
	// Each MIN/MAX is answered by an index or the rowid: events(ts), q60 and q1 by ts, the
	// table metrics of 1.x (until converted) by (res, ts) per resolution.
	var evMin, evMax sql.NullInt64
	err = sdb.QueryRow(`SELECT COUNT(*), MIN(ts), MAX(ts) FROM events`).Scan(&mi.Events, &evMin, &evMax)
	take := func(t sql.NullInt64, scale int64) {
		if !t.Valid {
			return
		}
		ms := t.Int64 * scale
		if mi.Since == 0 || ms < mi.Since {
			mi.Since = ms
		}
		if ms > mi.Last {
			mi.Last = ms
		}
	}
	take(evMin, 1)
	take(evMax, 1)
	minMax := func(query string, scale int64, args ...any) {
		if err != nil {
			return
		}
		var lo, hi sql.NullInt64
		if err = sdb.QueryRow(`SELECT MIN(ts) FROM `+query, args...).Scan(&lo); err == nil {
			err = sdb.QueryRow(`SELECT MAX(ts) FROM `+query, args...).Scan(&hi)
		}
		take(lo, scale)
		take(hi, scale)
	}
	// has reports whether the table exists; a failing check is the error of the whole look.
	has := func(name string) bool {
		ok, e := hasTable(sdb, name)
		if e != nil && err == nil {
			err = e
		}
		return ok && e == nil
	}
	for _, t := range []string{"q60", "q1"} {
		if has(t) {
			minMax(t, 1000)
		}
	}
	if has("metrics") {
		for _, res := range []int64{oldResMinute, oldRes5Min, oldResHour} {
			minMax(`metrics WHERE res = ?`, 1, res)
		}
	}
	if err != nil {
		mi.Error = i18n.PackKey("err.db.not_ours")
		if strings.Contains(err.Error(), "locked") {
			mi.Error = i18n.PackKey("err.db.locked")
		}
		return mi
	}
	if t := missingTable(sdb, metricsMigrations[:v]); t != "" {
		mi.Error = i18n.PackKey("err.db.no_table", "table", t)
		return mi
	}
	mi.Valid = true
	return mi
}
