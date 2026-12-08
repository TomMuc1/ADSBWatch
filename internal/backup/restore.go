// Package backup builds the backup ZIP and puts its databases and settings in place of the
// current ones (SPEC 8): everything is unpacked and checked first, and if one part cannot be
// replaced, the ones already replaced are taken back.
package backup

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
)

const (
	// DBName is the entry of the overflight database, whatever its file is called.
	DBName = "adsbwatch.db"
	// MetricsName is the entry of the reception values and system events (store.MetricsPath).
	// A backup of 1.10.0 or older has none: they are still in its overflight database.
	MetricsName = store.MetricsFileName
	// UploadName is where an uploaded backup is kept in the data folder.
	UploadName = "restore.part"
	// MaxUpload is the largest ZIP that is accepted.
	MaxUpload = 1 << 30
	// MinFreeBytes must be free in the data folder before a backup is restored.
	MinFreeBytes = reflist.MinFreeBytes
)

// maxSettings bounds config.json in a backup.
const maxSettings = 1 << 20

// maxUnpacked bounds the entries together (a variable for tests).
var maxUnpacked uint64 = 2 << 30

// Targets are the running databases.
type Targets struct {
	// Overflights and Aircraft put the file at src in place ("" = empty) and return where the
	// previous file is now; calling them with that path takes the replacement back.
	Overflights func(src string) (old string, err error)
	Metrics     func(src string) (old string, err error)
	Aircraft    func(src string) (old string, err error)
	// List puts the aircraft list in place, "" = none. It changes nothing if it fails.
	List func(src string) error
	// Settings checks the config.json of a backup and returns what puts it into effect; that
	// returns how to take it back. Without config.json in the ZIP it is not called.
	Settings func(data []byte) (apply func() (undo func() error, err error), err error)
	// Free reports the free bytes in a folder; nil = not checked.
	Free func(dir string) (uint64, error)
	// Logf is optional.
	Logf func(format string, args ...interface{})
}

// CheckSpace refuses to work in a folder with too little free space.
func CheckSpace(dir string, free func(string) (uint64, error)) error {
	if free == nil {
		return nil
	}
	n, err := free(dir)
	if err != nil {
		return i18n.E("err.restore.write", "error", err.Error())
	}
	if n < MinFreeBytes {
		return i18n.E("err.reflist.no_space", "free", n>>20)
	}
	return nil
}

// Restore replaces the databases in dir by those in the ZIP at zipPath. On an error the
// databases are as before. metrics.db goes first: without one in the ZIP it becomes empty,
// and the overflight database of the backup moves its values there when it is opened.
func Restore(ctx context.Context, zipPath, dir string, t Targets) error {
	if err := CheckSpace(dir, t.Free); err != nil {
		return err
	}
	files := map[string]string{} // entry name -> unpacked file
	defer func() {
		for name := range files {
			swap.Remove(filepath.Join(dir, name+swap.TmpSuffix)) // gone already if it was used
		}
	}()
	if err := unpack(ctx, zipPath, dir, files); err != nil {
		return err
	}
	if err := check(files); err != nil {
		return err
	}

	var apply func() (func() error, error)
	if p, ok := files[ConfigName]; ok && t.Settings != nil {
		data, err := os.ReadFile(p)
		if err != nil {
			return fileError(ConfigName, i18n.E("err.restore.write", "error", err.Error()))
		}
		if apply, err = t.Settings(data); err != nil {
			return fileError(ConfigName, err)
		}
	}

	oldM, err := t.Metrics(files[MetricsName])
	if err != nil {
		return fileError(MetricsName, err)
	}
	oldDB, err := t.Overflights(files[DBName])
	if err != nil {
		return takeBack(fileError(DBName, err), step{t.Metrics, oldM})
	}
	oldAC, err := t.Aircraft(files[acdb.FileName])
	if err != nil {
		return takeBack(fileError(acdb.FileName, err), step{t.Overflights, oldDB}, step{t.Metrics, oldM})
	}
	var undo func() error
	if apply != nil {
		if undo, err = apply(); err != nil {
			return takeBack(fileError(ConfigName, err), step{t.Aircraft, oldAC}, step{t.Overflights, oldDB}, step{t.Metrics, oldM})
		}
	}
	if err := t.List(files[reflist.FileName]); err != nil {
		cause := fileError(reflist.FileName, err)
		if undo != nil {
			if err := undo(); err != nil {
				cause = i18n.E("err.restore.rollback", "error", err)
			}
		}
		return takeBack(cause, step{t.Aircraft, oldAC}, step{t.Overflights, oldDB}, step{t.Metrics, oldM})
	}
	for _, p := range []string{oldDB, oldM, oldAC} {
		if p != "" {
			if err := swap.Remove(p); err != nil && t.Logf != nil {
				t.Logf("restore: %v", err)
			}
		}
	}
	return nil
}

type step struct {
	replace func(string) (string, error)
	old     string
}

// takeBack puts the previous files back after cause stopped the restore.
func takeBack(cause error, steps ...step) error {
	for _, s := range steps {
		newer, err := s.replace(s.old)
		if err != nil {
			return i18n.E("err.restore.rollback", "error", err)
		}
		if newer != "" {
			swap.Remove(newer)
		}
	}
	return cause
}

func fileError(name string, err error) error {
	return i18n.E("err.restore.file", "name", name, "error", err)
}

// unpack checks the names and sizes in the ZIP and writes the entries into dir.
func unpack(ctx context.Context, zipPath, dir string, files map[string]string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return i18n.E("err.restore.not_zip")
	}
	defer zr.Close()
	var total uint64
	seen := map[string]bool{}
	for _, f := range zr.File {
		switch f.Name {
		case DBName, MetricsName, acdb.FileName, reflist.FileName, ConfigName: // exactly these, no folders
		default:
			return i18n.E("err.restore.content", "name", shorten(f.Name))
		}
		if seen[f.Name] || !f.Mode().IsRegular() {
			return i18n.E("err.restore.content", "name", f.Name)
		}
		seen[f.Name] = true
		if f.UncompressedSize64 > maxUnpacked || total+f.UncompressedSize64 > maxUnpacked {
			return i18n.E("err.reflist.file_too_large", "mb", maxUnpacked>>20)
		}
		total += f.UncompressedSize64
		if f.Name == ConfigName && f.UncompressedSize64 > maxSettings {
			return i18n.E("err.reflist.file_too_large", "mb", maxSettings>>20)
		}
	}
	for _, name := range []string{DBName, acdb.FileName} {
		if !seen[name] {
			return i18n.E("err.restore.missing", "name", name)
		}
	}
	for _, f := range zr.File {
		dst := filepath.Join(dir, f.Name+swap.TmpSuffix)
		files[f.Name] = dst
		if err := extract(ctx, f, dst); err != nil {
			return fileError(f.Name, i18n.E("err.restore.write", "error", err.Error()))
		}
	}
	return nil
}

func shorten(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// extract writes one entry to a new file. The ZIP reader checks length and checksum.
func extract(ctx context.Context, f *zip.File, dst string) error {
	if err := swap.Remove(dst); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(ctxReader{ctx, rc}, int64(f.UncompressedSize64)+1))
	if err == nil && uint64(n) != f.UncompressedSize64 {
		err = zip.ErrFormat
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// check looks at every unpacked file before anything is replaced.
func check(files map[string]string) error {
	p := files[DBName]
	switch fi := store.Inspect(p); {
	case fi.Valid && fi.Size > 0:
	case fi.Error != "":
		return i18n.E("err.restore.file", "name", DBName, "error", fi.Error)
	default:
		return fileError(DBName, i18n.E("err.db.not_ours"))
	}
	if p, ok := files[MetricsName]; ok {
		switch mi := store.InspectMetrics(p); {
		case mi.Valid:
		case mi.Error != "":
			return i18n.E("err.restore.file", "name", MetricsName, "error", mi.Error)
		default:
			return fileError(MetricsName, i18n.E("err.db.not_ours"))
		}
	}
	if err := acdb.Inspect(files[acdb.FileName]); err != nil {
		return fileError(acdb.FileName, err)
	}
	if p, ok := files[reflist.FileName]; ok {
		l, err := reflist.Open(p)
		if err != nil {
			return fileError(reflist.FileName, err)
		}
		l.Close()
	}
	return nil
}

// Clean removes what an interrupted restore or clear left next to the overflight database at
// dbPath. A database that was moved aside and has no successor is moved back.
func Clean(dbPath string) error {
	dir := filepath.Dir(dbPath)
	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	for _, p := range []string{dbPath, store.MetricsPath(dbPath), filepath.Join(dir, acdb.FileName), filepath.Join(dir, reflist.FileName)} {
		old := p + swap.OldSuffix
		if _, err := os.Stat(old); err != nil {
			continue
		}
		if _, err := os.Stat(p); os.IsNotExist(err) {
			keep(os.Rename(old, p))
		} else if err == nil {
			keep(swap.Remove(old))
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		keep(err)
	}
	for _, e := range ents {
		n := e.Name()
		// *.dl.tmp: copies of a backup that a power cut interrupted
		if !e.IsDir() && (n == UploadName || strings.Contains(n, swap.TmpSuffix) || strings.HasPrefix(n, "backup-") && strings.HasSuffix(n, ".dl.tmp")) {
			keep(os.Remove(filepath.Join(dir, n)))
		}
	}
	return first
}
