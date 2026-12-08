package backup

// Building the backup ZIP (SPEC 8), for the download and for the automatic backup.

import (
	"archive/zip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
)

// ConfigName is the entry of the settings.
const ConfigName = config.FileName

// Source provides what goes into a backup.
type Source struct {
	// Dir takes the temporary copies (*.dl.tmp).
	Dir string
	// The copy functions write a consistent copy to dst, which does not exist yet.
	// A nil function is left out, and so is the list if none is loaded.
	Overflights, Metrics, Aircraft, List func(dst string) error
	// Settings returns config.json without the mail password; nil = left out.
	Settings func() ([]byte, error)
}

// Bundle holds the copies of one backup. Close removes them.
type Bundle struct {
	parts    []part
	settings []byte
}

type part struct{ entry, path string }

// Prepare makes all copies, so that a failure shows before the first byte of a ZIP.
func Prepare(s Source) (b *Bundle, err error) {
	b = &Bundle{}
	defer func() {
		if err != nil {
			b.Close()
			b = nil
		}
	}()
	for _, p := range []struct {
		entry  string
		copyTo func(dst string) error
	}{{DBName, s.Overflights}, {MetricsName, s.Metrics}, {acdb.FileName, s.Aircraft}, {reflist.FileName, s.List}} {
		if p.copyTo == nil {
			continue
		}
		tmp, err := tempName(s.Dir, "backup-*.dl.tmp")
		if err != nil {
			return b, err
		}
		b.parts = append(b.parts, part{p.entry, tmp})
		if err := p.copyTo(tmp); err != nil {
			if errors.Is(err, reflist.ErrNotLoaded) {
				os.Remove(tmp)
				b.parts = b.parts[:len(b.parts)-1]
				continue
			}
			return b, err
		}
	}
	if s.Settings != nil {
		if b.settings, err = s.Settings(); err != nil {
			return b, err
		}
	}
	return b, nil
}

// Write writes the ZIP to w.
func (b *Bundle) Write(w io.Writer, modified time.Time) error {
	zw := zip.NewWriter(w)
	create := func(name string) (io.Writer, error) {
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: modified})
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
