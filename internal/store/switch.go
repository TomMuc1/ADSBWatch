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
	if err := w.write(now); err != nil {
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

// FileInfo describes a possible database file (see Inspect).
type FileInfo struct {
	Exists bool   `json:"exists"`
	Valid  bool   `json:"valid"` // an ADSBWatch database this version can use
	Error  string `json:"error,omitempty"`
	Passes int    `json:"passes"`
	Size   int64  `json:"size_bytes"`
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
