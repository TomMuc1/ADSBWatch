package web

// Backup of all databases as one ZIP (SPEC 8).

import (
	"archive/zip"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/reflist"
)

// Entry names in a backup ZIP. The overflight database is stored under this name
// whatever its file is called.
const backupDBName = backup.DBName

// backup serves GET /api/backup: consistent copies of the overflight database, the aircraft
// database and (only if one is loaded) the aircraft list in one ZIP. All copies are made
// before the first byte is sent, so a failure never leaves half a file at the browser.
// The temporary copies (*.dl.tmp in the data folder) are removed in every case.
func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.DBCopy == nil || s.ACCopy == nil || s.ACDir == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.UTC
	}
	now := s.now()
	setHeaders := func() {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="adsbwatch-backup-`+now.In(loc).Format("2006-01-02-1504")+`.zip"`)
		w.Header().Set("Cache-Control", "no-store")
	}
	if r.Method == http.MethodHead {
		setHeaders() // no copies just for the headers
		return
	}

	parts := []struct {
		entry  string
		copyTo func(dst string) error
		path   string
	}{
		{entry: backupDBName, copyTo: s.DBCopy},
		{entry: acdb.FileName, copyTo: s.ACCopy},
		{entry: reflist.FileName, copyTo: s.RefCopy},
	}
	defer func() {
		for _, p := range parts {
			if p.path != "" {
				os.Remove(p.path)
				os.Remove(p.path + "-journal")
			}
		}
	}()
	dir := s.ACDir()
	for i := range parts {
		p := &parts[i]
		if p.copyTo == nil {
			continue
		}
		tmp, err := tempName(dir, "backup-*.dl.tmp")
		if err != nil {
			s.httpError(w, r, http.StatusInternalServerError, "err.download.copy", "error", err.Error())
			return
		}
		p.path = tmp
		if err := p.copyTo(tmp); err != nil {
			if errors.Is(err, reflist.ErrNotLoaded) {
				os.Remove(tmp)
				p.path = ""
				continue
			}
			s.httpError(w, r, http.StatusConflict, "err.download.copy", "error", s.msg(r, err))
			return
		}
	}

	setHeaders()
	zw := zip.NewWriter(w)
	for _, p := range parts {
		if p.path == "" {
			continue
		}
		if err := addToZip(zw, p.entry, p.path, now); err != nil {
			panic(http.ErrAbortHandler) // headers are out: cut the connection, no half file
		}
	}
	if err := zw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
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

func addToZip(zw *zip.Writer, entry, path string, modified time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Deflate, Modified: modified})
	if err != nil {
		return err
	}
	_, err = io.Copy(zf, f)
	return err
}
