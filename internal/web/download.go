package web

import (
	"archive/zip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/store"
)

// Names under /api/download/ that mean "a fresh copy of the running database".
const (
	dlCurrentDB   = "adsbwatch.db"
	dlCurrentACDB = acdb.FileName
	dlRefList     = "reflist" // the aircraft list as gzip CSV
)

// download serves GET /api/download/<name>. Only the two running databases and file names
// that appear verbatim in the archive or backup listing are served; the name from the request
// is only ever compared, never used to build a path. Everything else is 404.
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/download/")
	switch name {
	case dlRefList:
		if s.RefList != nil {
			s.downloadReflist(w, r)
			return
		}
	case dlCurrentDB:
		if s.DBCopy != nil && s.Config != nil {
			p := s.Config.DBPath()
			s.serveCopy(w, r, filepath.Dir(p), "adsbwatch", filepath.Base(p), s.DBCopy)
			return
		}
	case dlCurrentACDB:
		if s.ACCopy != nil && s.ACDir != nil {
			s.serveCopy(w, r, s.ACDir(), "aircraft", acdb.FileName, s.ACCopy)
			return
		}
	default:
		if s.Config != nil {
			dir := filepath.Dir(s.Config.DBPath())
			for _, a := range store.ListArchives(dir) {
				if !a.Packing && a.Name == name {
					serveFile(w, r, filepath.Join(dir, a.Name), a.Name)
					return
				}
			}
		}
		if s.ACDir != nil {
			dir := s.ACDir()
			for _, b := range acdb.ListBackups(dir) {
				if b.Name == name {
					serveFile(w, r, filepath.Join(dir, b.Name), b.Name)
					return
				}
			}
		}
	}
	s.httpError(w, r, http.StatusNotFound, "err.download.not_found")
}

// serveFile sends an existing archive or backup unchanged as an attachment.
func serveFile(w http.ResponseWriter, r *http.Request, path, name string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// serveCopy makes a consistent copy of a running database in a temporary file next to it
// (*.dl.tmp, removed afterwards in every case) and streams it as <prefix>-current-<time>.zip
// with one entry named entry.
func (s *Server) serveCopy(w http.ResponseWriter, r *http.Request, dir, prefix, entry string, copyTo func(dst string) error) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.UTC
	}
	now := s.now()
	setHeaders := func() {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+prefix+"-current-"+now.In(loc).Format("20060102-1504")+`.zip"`)
		w.Header().Set("Cache-Control", "no-store")
	}
	if r.Method == http.MethodHead {
		setHeaders() // no copy just for the headers
		return
	}
	tf, err := os.CreateTemp(dir, prefix+"-*.dl.tmp")
	if err != nil {
		s.httpError(w, r, http.StatusInternalServerError, "err.download.copy", "error", err.Error())
		return
	}
	tmp := tf.Name()
	tf.Close()
	os.Remove(tmp) // VACUUM INTO needs a target that does not exist
	defer func() {
		os.Remove(tmp)
		os.Remove(tmp + "-journal")
	}()
	if err := copyTo(tmp); err != nil {
		s.httpError(w, r, http.StatusConflict, "err.download.copy", "error", s.msg(r, err))
		return
	}
	f, err := os.Open(tmp)
	if err != nil {
		s.httpError(w, r, http.StatusInternalServerError, "err.download.copy", "error", err.Error())
		return
	}
	defer f.Close()
	setHeaders()
	zw := zip.NewWriter(w)
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Deflate, Modified: now})
	if err != nil {
		return
	}
	if _, err := io.Copy(zf, f); err != nil {
		return // connection gone; headers are already out
	}
	zw.Close()
}
