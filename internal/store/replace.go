package store

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/swap"
)

// readersWait is how long Replace waits for pages that are reading the database.
var readersWait = 15 * time.Second

// freeBytes reports the space available in dir (replaceable in tests).
var freeBytes = FreeBytes

// totalBytes reports the size of the file system of dir (replaceable in tests).
var totalBytes = TotalBytes

// TotalBytes returns the size of the file system that holds dir.
func TotalBytes(dir string) (uint64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return uint64(fs.Blocks) * uint64(fs.Bsize), nil
}

// FreeBytes returns the space available in dir to this user.
func FreeBytes(dir string) (uint64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), nil
}

// Replace puts the database file at src in the place of the current one, or an empty database
// if src is "" (clear). It writes the queue, checkpoints, waits for pages that are reading and
// renames the current file to <name>.old, which it returns; the caller deletes it, or takes the
// replacement back with Replace(now, old). A database of an older version is migrated when it is
// opened. If anything fails, the previous database stays in use and src stays where it was.
func (w *Writer) Replace(now time.Time, src string) (old string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return "", ErrNoDB
	}
	if err := w.writeMain(now); err != nil {
		return "", i18n.E("err.db.pending_write", "error", err)
	}
	path := w.db.Path
	use, old, err := w.exchange(w.db, src, w.open)
	w.db = use
	if err != nil {
		return "", err
	}
	w.pathShown = path
	w.ids = map[uint64]idRec{} // row ids belong to the previous database
	w.sysEvent(now, "info", i18n.PackKey("event.db_replaced"))
	return old, nil
}

// ReplaceMetrics does for metrics.db what Replace does for the overflight database: it writes
// the waiting reception values and system events to the current file first. To take a
// replacement back, call it with the returned path.
func (w *Writer) ReplaceMetrics(now time.Time, src string) (old string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mdb == nil {
		return "", ErrNoDB
	}
	if err := w.writeMetrics(); err != nil {
		return "", i18n.E("err.db.pending_write", "error", err)
	}
	open := OpenMetrics
	if w.OpenMetrics != nil {
		open = w.OpenMetrics
	}
	use, old, err := w.exchange(w.mdb, src, open)
	w.mdb = use
	if use == nil {
		w.failMetrics(now, err) // the next write tries again
	}
	if err != nil {
		return "", err
	}
	w.m.moveTry = time.Time{}
	if w.Daily != nil && w.mdb != nil {
		// The counter continues with the day of the file now in use, or starts empty.
		if err := w.restoreDaily(now); err != nil {
			w.logf("daily figures: %v", err)
		}
	}
	return old, nil
}

// ClearMetrics empties metrics.db (reception values and system events); the overflight
// database is not touched. The previous file is deleted; an event in the new file says so.
func (w *Writer) ClearMetrics(now time.Time) error {
	old, err := w.ReplaceMetrics(now, "")
	if err != nil {
		return err
	}
	if old != "" {
		if err := swap.Remove(old); err != nil {
			return err
		}
	}
	w.SystemEvent(now, "info", i18n.PackKey("event.metricsdb_cleared"))
	return nil
}

// exchange puts the file at src (or an empty one) in the place of the open database cur and
// opens it with open. It returns the database in use afterwards: the new one, or after a
// failure cur reopened (nil if even that fails); old is where the previous file is now.
func (w *Writer) exchange(cur *DB, src string, open func(string) (*DB, error)) (use *DB, old string, err error) {
	// A checkpoint held up by a reader is not an error but a result.
	var busy, logged, moved int
	if err := cur.SQL.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &moved); err != nil {
		return cur, "", fmt.Errorf("Checkpoint: %v", err)
	}
	if busy != 0 {
		return cur, "", i18n.E("err.replace.busy")
	}
	path := cur.Path
	if src != "" {
		st, err := os.Stat(path)
		if err != nil {
			return cur, "", err
		}
		free, err := freeBytes(filepath.Dir(path))
		if err != nil {
			return cur, "", i18n.E("err.replace.free_space", "error", err.Error())
		}
		if need := uint64(st.Size()) + uint64(st.Size())/10; free < need {
			return cur, "", i18n.E("err.replace.no_space", "need", need>>20, "free", free>>20)
		}
	}
	reopen := func() *DB {
		d, _ := open(path) // try to continue with the old file
		return d
	}
	if err := cur.Close(); err != nil {
		return reopen(), "", err
	}
	// Close does not wait for queries that are still running. Their connections must be gone
	// before the file is renamed: SQLite finds the log by name, so the last of them would
	// remove the log of the new database. The log of the old one must be gone or empty, too.
	for end := time.Now().Add(readersWait); cur.SQL.Stats().OpenConnections > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if wal, err := os.Stat(path + "-wal"); cur.SQL.Stats().OpenConnections > 0 || (err == nil && wal.Size() > 0) {
		return reopen(), "", i18n.E("err.replace.busy")
	}
	sw, err := swap.In(path, src)
	if err != nil {
		return reopen(), "", i18n.E("err.replace.rename", "error", err.Error())
	}
	nd, err := open(path)
	if err != nil {
		if e := sw.Undo(); e != nil {
			w.logf("database: taking the replacement back failed: %v", e)
		}
		return reopen(), "", i18n.E("err.replace.new_db", "error", err)
	}
	return nd, sw.Old, nil
}
