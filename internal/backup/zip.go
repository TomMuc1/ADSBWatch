package backup

// Building the backup ZIP (SPEC 8).

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/swap"
)

// ConfigName is the entry of the settings.
const ConfigName = config.FileName

// Source provides what goes into a backup.
type Source struct {
	// Dir takes the temporary copies (*.dl.tmp).
	Dir string
	// The copy functions write a consistent copy to dst, which does not exist yet.
	// A nil function is left out, and so is the list if none is loaded.
	Overflights, Metrics, Aircraft func(ctx context.Context, dst string) error
	List                           func(dst string) error
	// Settings returns config.json without the mail password; nil = left out.
	Settings func() ([]byte, error)
	// Size is the size of the databases: the copies need that and SpareBytes in Dir. Free reports the free
	// bytes in a folder. Either may be nil = not checked.
	Size func() uint64
	Free func(dir string) (uint64, error)
}

// Bundle holds the copies of one backup. Close removes them.
type Bundle struct {
	parts    []part
	settings []byte
	// Missing are the files that could not be read: the backup goes without them.
	Missing []string
}

type part struct{ entry, path string }

// SpareBytes stay free in the data folder whatever a backup or a restore writes there.
const SpareBytes = 1 << 30

// room returns the error key with the bytes needed and free unless dir has space for size bytes and SpareBytes
// more.
func room(dir string, free func(string) (uint64, error), size uint64, key string) error {
	if free == nil {
		return nil
	}
	n, err := free(dir)
	if err != nil {
		return err
	}
	if n < SpareBytes || n-SpareBytes < size {
		return i18n.E(key, "need", mbUp(size)+SpareBytes>>20, "free", n>>20)
	}
	return nil
}

func mbUp(n uint64) uint64 {
	mb := n >> 20
	if n&(1<<20-1) != 0 {
		mb++
	}
	return mb
}

const errNoSpace = "err.backup.no_space"

// Prepare makes all copies, so that a failure shows before the first byte of a ZIP. The end of ctx stops it. A
// database that cannot be read must not keep the others from being saved: it is left out and named in Missing, unless
// there is none left.
func Prepare(ctx context.Context, s Source) (b *Bundle, err error) {
	b = &Bundle{}
	if s.Size != nil {
		if err := room(s.Dir, s.Free, s.Size(), errNoSpace); err != nil {
			return nil, err
		}
	}
	defer func() {
		if err != nil {
			b.Close()
			b = nil
		}
	}()
	var list func(context.Context, string) error
	if s.List != nil {
		list = func(_ context.Context, dst string) error { return s.List(dst) }
	}
	var unreadable error
	for _, p := range []struct {
		entry  string
		copyTo func(ctx context.Context, dst string) error
	}{{DBName, s.Overflights}, {MetricsName, s.Metrics}, {acdb.FileName, s.Aircraft}, {reflist.FileName, list}} {
		if p.copyTo == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return b, err
		}
		tmp, err := tempName(s.Dir, "backup-*.dl.tmp")
		if err != nil {
			return b, err
		}
		b.parts = append(b.parts, part{p.entry, tmp})
		if err := p.copyTo(ctx, tmp); err != nil {
			if errors.Is(err, reflist.ErrNotLoaded) {
				os.Remove(tmp)
				b.parts = b.parts[:len(b.parts)-1]
				continue
			}
			if ctx.Err() != nil || sqlitedrv.Full(err) {
				return b, err
			}
			swap.Remove(tmp)
			b.parts = b.parts[:len(b.parts)-1]
			b.Missing = append(b.Missing, p.entry)
			unreadable = fileError(p.entry, err)
		}
	}
	if len(b.parts) == 0 && unreadable != nil {
		return b, unreadable
	}
	if s.Settings != nil {
		if b.settings, err = s.Settings(); err != nil {
			return b, err
		}
	}
	return b, nil
}

// Write writes the ZIP to w. The two large databases are only stored: their content is packed already, and
// a Raspberry Pi would deflate for many minutes to save little.
func (b *Bundle) Write(w io.Writer, modified time.Time) error {
	zw := zip.NewWriter(w)
	create := func(name string) (io.Writer, error) {
		method := zip.Deflate
		if name == DBName || name == MetricsName {
			method = zip.Store
		}
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: modified})
	}
	for _, p := range b.parts {
		f, err := os.Open(p.path)
		if err != nil {
			return err
		}
		zf, err := create(p.entry)
		if err == nil {
			_, err = io.Copy(zf, f)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	if b.settings != nil {
		zf, err := create(ConfigName)
		if err != nil {
			return err
		}
		if _, err := zf.Write(b.settings); err != nil {
			return err
		}
	}
	return zw.Close()
}

// Close removes the copies.
func (b *Bundle) Close() {
	for _, p := range b.parts {
		os.Remove(p.path)
		os.Remove(p.path + "-journal")
	}
	b.parts = nil
}

// tempName returns an unused file name in dir. The file does not exist: VACUUM INTO and the
// list copy need a new target.
func tempName(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(filepath.Clean(dir), pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	return name, os.Remove(name)
}
