package store

import (
	"database/sql"
	"os"
	"strings"
	"time"

	"adsbwatch/internal/i18n"
)

// CopyTo writes everything queued, then makes a consistent copy of the open database at dst
// (VACUUM INTO). dst must not exist. The original stays untouched. Needs an open database.
func (w *Writer) CopyTo(dst string, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return ErrNoDB
	}
	if _, err := os.Stat(dst); err == nil {
		return i18n.E("err.db.target_exists")
	}
	if err := w.writeMain(now); err != nil {
		return i18n.E("err.db.pending_write", "error", err)
	}
	if _, err := w.db.SQL.Exec(`VACUUM INTO ?`, dst); err != nil {
		os.Remove(dst)
		return i18n.E("err.db.copy", "error", err.Error())
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	return nil
}

// CopyMetricsTo does for metrics.db what CopyTo does for the overflight database.
func (w *Writer) CopyMetricsTo(dst string, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mdb == nil {
		return ErrNoDB
	}
	if _, err := os.Stat(dst); err == nil {
		return i18n.E("err.db.target_exists")
	}
	if err := w.writeMetrics(); err != nil {
		return i18n.E("err.db.pending_write", "error", err)
	}
	if _, err := w.mdb.SQL.Exec(`VACUUM INTO ?`, dst); err != nil {
		os.Remove(dst)
		return i18n.E("err.db.copy", "error", err.Error())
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
	sdb, err := sql.Open("sqlite", "file:"+(&urlPath{path}).String()+"?mode=ro&_pragma=busy_timeout(2000)")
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
	fi.Valid = true
	return fi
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
	sdb, err := sql.Open("sqlite", "file:"+(&urlPath{path}).String()+"?mode=ro&_pragma=busy_timeout(2000)")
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
	// Each MIN/MAX is answered by an index: events(ts), metrics(res, ts) per resolution.
	var evMin, evMax sql.NullInt64
	err = sdb.QueryRow(`SELECT COUNT(*), MIN(ts), MAX(ts) FROM events`).Scan(&mi.Events, &evMin, &evMax)
	take := func(t sql.NullInt64) {
		if !t.Valid {
			return
		}
		if mi.Since == 0 || t.Int64 < mi.Since {
			mi.Since = t.Int64
		}
		if t.Int64 > mi.Last {
			mi.Last = t.Int64
		}
	}
	take(evMin)
	take(evMax)
	for _, res := range []int64{resMinute, res5Min, resHour} {
		if err != nil {
			break
		}
		var lo, hi sql.NullInt64
		if err = sdb.QueryRow(`SELECT MIN(ts) FROM metrics WHERE res = ?`, res).Scan(&lo); err == nil {
			err = sdb.QueryRow(`SELECT MAX(ts) FROM metrics WHERE res = ?`, res).Scan(&hi)
		}
		take(lo)
		take(hi)
	}
	if err != nil {
		mi.Error = i18n.PackKey("err.db.not_ours")
		if strings.Contains(err.Error(), "locked") {
			mi.Error = i18n.PackKey("err.db.locked")
		}
		return mi
	}
	mi.Valid = true
	return mi
}
