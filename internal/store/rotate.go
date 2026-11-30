package store

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"adsbwatch/internal/i18n"
)

// readersWait is how long archiving waits for pages that are reading the database.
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

// RotateInfo describes a started rotation. The new database is already in use; the old file
// is packed in the background (Done delivers the result once, then closes).
type RotateInfo struct {
	Archive string // path of the ZIP that will exist when packing succeeded
	OldDB   string // path of the renamed old database (deleted after a verified ZIP)
	Done    <-chan error
}

// Rotate archives the current database and starts a new, empty one (SPEC K8): it writes the
// queue, checkpoints, checks the free space, renames adsbwatch.db to adsbwatch-YYYYMMDD-HHMM.db
// (Europe/Berlin), opens a fresh database and packs the old file into a ZIP in the background.
// The old file is deleted only after the ZIP was read back successfully. Nothing is changed
// when a check fails. The aircraft database is not touched.
func (w *Writer) Rotate(now time.Time) (RotateInfo, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var info RotateInfo
	if w.db == nil {
		return info, ErrNoDB
	}
	if err := w.write(now); err != nil {
		return info, i18n.E("err.db.pending_write", "error", err)
	}
	// A checkpoint held up by a reader is not an error but a result.
	var busy, logged, moved int
	if err := w.db.SQL.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &moved); err != nil {
		return info, fmt.Errorf("Checkpoint: %v", err)
	}
	if busy != 0 {
		return info, i18n.E("err.archive.busy")
	}
	path := w.db.Path
	dir := filepath.Dir(path)
	st, err := os.Stat(path)
	if err != nil {
		return info, err
	}
	free, err := freeBytes(dir)
	if err != nil {
		return info, i18n.E("err.archive.free_space", "error", err.Error())
	}
	if need := uint64(st.Size()) + uint64(st.Size())/10; free < need {
		return info, i18n.E("err.archive.no_space", "need", need>>20, "free", free>>20)
	}
	loc, lerr := time.LoadLocation("Europe/Berlin")
	if lerr != nil {
		loc = time.UTC
	}
	base := "adsbwatch-" + now.In(loc).Format("20060102-1504")
	oldDB, zipPath := filepath.Join(dir, base+".db"), filepath.Join(dir, base+".zip")
	for _, p := range []string{oldDB, zipPath, zipPath + ".part"} {
		if _, err := os.Stat(p); err == nil {
			return info, i18n.E("err.archive.exists", "name", filepath.Base(p))
		}
	}
	old := w.db
	w.db = nil
	if err := old.Close(); err != nil {
		w.db, _ = w.open(path)
		return info, err
	}
	// Close does not wait for queries that are still running. Their connections must be gone
	// before the file is renamed: SQLite finds the log by name, so the last of them would
	// remove the log of the new database. The log of the old one must be gone or empty, too.
	for end := time.Now().Add(readersWait); old.SQL.Stats().OpenConnections > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if wal, err := os.Stat(path + "-wal"); old.SQL.Stats().OpenConnections > 0 || (err == nil && wal.Size() > 0) {
		w.db, _ = w.open(path)
		return info, i18n.E("err.archive.busy")
	}
	if err := os.Rename(path, oldDB); err != nil {
		w.db, _ = w.open(path) // try to continue with the old file
		return info, i18n.E("err.archive.rename", "error", err.Error())
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	nd, err := w.open(path)
	if err != nil {
		os.Remove(path + "-wal") // of the new database, must not be applied to the old one
		os.Remove(path + "-shm")
		os.Rename(oldDB, path) // roll back
		w.db, _ = w.open(path)
		return info, i18n.E("err.archive.new_db", "error", err)
	}
	w.db, w.pathShown = nd, path
	w.ids = map[uint64]idRec{} // row ids belong to the old database
	w.sysEvent(now, "info", i18n.PackKey("event.archive_started", "name", filepath.Base(zipPath)))
	// The reception values continue in the new database; before the old file is packed away.
	if err := copyMetrics(nd, oldDB); err != nil {
		w.sysEvent(now, "warn", i18n.PackKey("event.metrics_copy_failed", "error", err.Error()))
	}
	done := make(chan error, 1)
	go func() {
		err := packArchive(oldDB, zipPath)
		w.mu.Lock()
		if err != nil {
			w.sysEvent(w.now(), "error", i18n.PackKey("event.archive_failed", "name", filepath.Base(oldDB), "error", err))
			w.logf("archiving failed: %v", err)
		} else {
			w.sysEvent(w.now(), "info", i18n.PackKey("event.archive_done", "name", filepath.Base(zipPath)))
		}
		w.mu.Unlock()
		done <- err
		close(done)
	}()
	return RotateInfo{Archive: zipPath, OldDB: oldDB, Done: done}, nil
}

// packArchive zips src into zipPath, reads the ZIP back and only then deletes src.
func packArchive(src, zipPath string) error {
	part := zipPath + ".part"
	if err := writeZip(src, part); err != nil {
		os.Remove(part)
		return err
	}
	if err := verifyZip(part, filepath.Base(src)); err != nil {
		os.Remove(part)
		return err
	}
	if err := os.Rename(part, zipPath); err != nil {
		os.Remove(part)
		return err
	}
	return os.Remove(src)
}

func writeZip(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(out)
	werr := func() error {
		w, err := zw.Create(filepath.Base(src))
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, in); err != nil {
			return err
		}
		return zw.Close()
	}()
	if cerr := out.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// verifyZip reads the entry completely (the CRC is checked) and compares its size with the source.
func verifyZip(zipPath, name string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		n, err := io.Copy(io.Discard, rc)
		if err != nil {
			return err
		}
		if uint64(n) != f.UncompressedSize64 {
			return errors.New("archive incomplete")
		}
		return nil
	}
	return errors.New("archive does not contain the database")
}

// Archive is one rotated database in the data folder.
type Archive struct {
	Name    string `json:"name"`
	Size    int64  `json:"size_bytes"`
	ModMS   int64  `json:"mod_ms"`
	Packing bool   `json:"packing"` // the .db is still being packed into a ZIP
}

// ListArchives lists adsbwatch-*.zip / adsbwatch-*.db in dir, newest first.
func ListArchives(dir string) []Archive {
	out := []Archive{}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "adsbwatch-") || e.IsDir() || !(strings.HasSuffix(n, ".zip") || strings.HasSuffix(n, ".db")) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		a := Archive{Name: n, Size: fi.Size(), ModMS: fi.ModTime().UnixMilli()}
		if strings.HasSuffix(n, ".db") {
			_, perr := os.Stat(strings.TrimSuffix(filepath.Join(dir, n), ".db") + ".zip.part")
			a.Packing = perr == nil
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out
}
