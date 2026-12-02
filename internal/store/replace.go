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
	if err := w.write(now); err != nil {
		return "", i18n.E("err.db.pending_write", "error", err)
	}
	// A checkpoint held up by a reader is not an error but a result.
	var busy, logged, moved int
	if err := w.db.SQL.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &moved); err != nil {
		return "", fmt.Errorf("Checkpoint: %v", err)
	}
	if busy != 0 {
		return "", i18n.E("err.replace.busy")
	}
	path := w.db.Path
	if src != "" {
		st, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		free, err := freeBytes(filepath.Dir(path))
		if err != nil {
			return "", i18n.E("err.replace.free_space", "error", err.Error())
		}
		if need := uint64(st.Size()) + uint64(st.Size())/10; free < need {
			return "", i18n.E("err.replace.no_space", "need", need>>20, "free", free>>20)
		}
	}
	cur := w.db
	w.db = nil
	if err := cur.Close(); err != nil {
		w.db, _ = w.open(path)
		return "", err
	}
	// Close does not wait for queries that are still running. Their connections must be gone
	// before the file is renamed: SQLite finds the log by name, so the last of them would
	// remove the log of the new database. The log of the old one must be gone or empty, too.
	for end := time.Now().Add(readersWait); cur.SQL.Stats().OpenConnections > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if wal, err := os.Stat(path + "-wal"); cur.SQL.Stats().OpenConnections > 0 || (err == nil && wal.Size() > 0) {
		w.db, _ = w.open(path)
		return "", i18n.E("err.replace.busy")
	}
	sw, err := swap.In(path, src)
	if err != nil {
		w.db, _ = w.open(path) // try to continue with the old file
		return "", i18n.E("err.replace.rename", "error", err.Error())
	}
	nd, err := w.open(path)
	if err != nil {
		if e := sw.Undo(); e != nil {
			w.logf("database: taking the replacement back failed: %v", e)
		}
		w.db, _ = w.open(path)
		return "", i18n.E("err.replace.new_db", "error", err)
	}
	w.db, w.pathShown = nd, path
	w.ids = map[uint64]idRec{} // row ids belong to the previous database
	w.sysEvent(now, "info", i18n.PackKey("event.db_replaced"))
	return sw.Old, nil
}
