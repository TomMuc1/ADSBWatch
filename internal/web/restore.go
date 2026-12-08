package web

// Clearing the databases and restoring a backup (SPEC 8). Each of them takes the job slot of
// the aircraft list: none runs while a list is imported, and no import starts meanwhile.

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
)

// fail answers with the error as JSON, like the other actions of the settings page.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, err error) {
	writeJSONStatus(w, code, map[string]interface{}{"ok": false, "error": s.msg(r, err)})
}

// claim reserves the job slot, or answers the request and returns false.
func (s *Server) claim(w http.ResponseWriter, r *http.Request) (*reflist.Claim, bool) {
	c, err := s.RefList.Claim()
	if err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return nil, false
	}
	return c, true
}

// clearOne runs one of the clear actions. apply tells whether the aircraft list has to be
// applied again afterwards.
func (s *Server) clearOne(w http.ResponseWriter, r *http.Request, clear func() error, apply bool) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	if clear == nil || s.RefList == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return
	}
	c, ok := s.claim(w, r)
	if !ok {
		return
	}
	done := false
	// Without a list there is nothing to apply, and a re-evaluation would only lose what is
	// known about old overflights.
	defer func() { c.Finish(done && apply && s.RefList.State().Loaded) }()
	if err := clear(); err != nil {
		code := http.StatusConflict
		if err == store.ErrNoDB {
			code = http.StatusServiceUnavailable
		}
		s.fail(w, r, code, err)
		return
	}
	done = true
	s.statsCache.clear() // the new database has the same path
	writeJSON(w, map[string]interface{}{"ok": true})
}

// dbClear serves POST /api/db/clear {}: an empty overflight database.
func (s *Server) dbClear(w http.ResponseWriter, r *http.Request) {
	s.clearOne(w, r, s.ClearDB, false)
}

// metricsClear serves POST /api/metricsdb/clear {}: an empty metrics.db (reception values
// and system events).
func (s *Server) metricsClear(w http.ResponseWriter, r *http.Request) {
	s.clearOne(w, r, s.ClearMetrics, false)
}

// acdbClear serves POST /api/acdb/clear {}: an empty aircraft database.
func (s *Server) acdbClear(w http.ResponseWriter, r *http.Request) {
	s.clearOne(w, r, s.ClearAircraft, true)
}

// backupRestore serves POST /api/backup/restore; the body is the backup ZIP.
func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	// Not a "simple" content type: the browser asks first (CORS preflight), so other web
	// pages cannot restore anything.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/octet-stream" {
		http.Error(w, "Content-Type must be application/octet-stream", http.StatusUnsupportedMediaType)
		return
	}
	if s.Restore == nil || s.RefList == nil || s.ACDir == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return
	}
	// The backup job slot first: a running download answers "already running" rather
	// than "the list is being worked on".
	if err := s.jobs.start(jobRestore, "", s.now()); err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return
	}
	defer func() { s.jobs.finish(s.now(), nil) }()
	c, ok := s.claim(w, r)
	if !ok {
		return
	}
	done := false
	defer func() { c.Finish(done) }()

	dir := s.ACDir()
	if err := backup.CheckSpace(dir, s.Free); err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	tooLarge := i18n.E("err.reflist.file_too_large", "mb", backup.MaxUpload>>20)
	if r.ContentLength > backup.MaxUpload {
		s.fail(w, r, http.StatusRequestEntityTooLarge, tooLarge)
		return
	}
	part := filepath.Join(dir, backup.UploadName)
	defer os.Remove(part)
	if err := receive(part, http.MaxBytesReader(w, r.Body, backup.MaxUpload)); err != nil {
		if err.Error() == "http: request body too large" {
			s.fail(w, r, http.StatusRequestEntityTooLarge, tooLarge)
			return
		}
		s.fail(w, r, http.StatusUnprocessableEntity, i18n.E("err.reflist.upload", "error", err.Error()))
		return
	}
	err := s.Restore(part, c.Restore)
	s.statsCache.clear() // also after a failure: the databases were reopened
	if err != nil {
		code := http.StatusUnprocessableEntity
		if errors.Is(err, store.ErrNoDB) {
			code = http.StatusServiceUnavailable
		}
		s.fail(w, r, code, err)
		return
	}
	done = true
	writeJSON(w, map[string]interface{}{"ok": true})
}

// receive writes src to a new file at path.
func receive(path string, src io.Reader) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
