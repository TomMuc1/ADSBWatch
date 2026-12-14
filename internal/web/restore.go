package web

// Clearing the databases and restoring a backup (SPEC 8). Each of them takes the job slot of
// the aircraft list: none runs while a list is imported, and no import starts meanwhile.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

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

// restoreKeep is how long a checked upload waits for its confirmation.
const restoreKeep = 15 * time.Minute

// pendingRestore is the one upload that is checked and waits for "Replace".
type pendingRestore struct {
	mu      sync.Mutex
	id      string
	files   *backup.Prepared // nil = nothing waits
	expires time.Time
	timer   *time.Timer
}

// keep stores files and returns the id that confirms them.
func (p *pendingRestore) keep(files *backup.Prepared, now time.Time) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drop()
	p.id, p.files, p.expires = id, files, now.Add(restoreKeep)
	p.timer = time.AfterFunc(restoreKeep, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.id == id {
			p.drop()
		}
	})
	return id, nil
}

// drop discards what waits; the caller holds mu.
func (p *pendingRestore) drop() {
	if p.files == nil {
		return
	}
	p.timer.Stop()
	p.files.Discard()
	p.id, p.files = "", nil
}

// discard drops the upload with this id, or whatever waits if id is "".
func (p *pendingRestore) discard(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id == "" || id == p.id {
		p.drop()
	}
}

// take hands out the upload with this id, once; nil if it is gone.
func (p *pendingRestore) take(id string, now time.Time) *backup.Prepared {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil || id != p.id {
		return nil
	}
	if now.After(p.expires) {
		p.drop()
		return nil
	}
	p.timer.Stop()
	files := p.files
	p.id, p.files = "", nil
	return files
}

// incoming is one file of an upload; size -1 = the whole body.
type incoming struct {
	name string
	size int64
}

// announced reads and checks the files named in the query (?size=…&name=… per file, in the
// order of the body). Without a size the body is one file.
func announced(q url.Values) ([]incoming, error) {
	sizes, names := q["size"], q["name"]
	if len(sizes) == 0 {
		f := incoming{name: q.Get("name"), size: -1}
		if f.name != "" && !restorable(f.name) {
			return nil, i18n.E("err.restore.type", "name", f.name)
		}
		return []incoming{f}, nil
	}
	if len(sizes) > backup.MaxFiles {
		return nil, i18n.E("err.restore.too_many", "n", len(sizes))
	}
	if len(names) != len(sizes) {
		return nil, i18n.E("err.web.bad_input")
	}
	var out []incoming
	var sum int64
	for i := range sizes {
		n, err := strconv.ParseInt(sizes[i], 10, 64)
		if err != nil || n < 0 {
			return nil, i18n.E("err.web.bad_input")
		}
		if !restorable(names[i]) {
			return nil, i18n.E("err.restore.type", "name", names[i])
		}
		if n > backup.MaxUpload || sum+n > backup.MaxUpload {
			return nil, i18n.E("err.restore.too_big", "size", fmt.Sprintf("%.1f GB", float64(sum)/(1<<30)+float64(n)/(1<<30)))
		}
		sum += n
		out = append(out, incoming{names[i], n})
	}
	return out, nil
}

func restorable(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".db", ".json":
		return true
	}
	return false
}

func tooBig() error { return i18n.E("err.reflist.file_too_large", "mb", backup.MaxUpload>>20) }

// backupRestore serves POST /api/backup/restore; the body holds the files one after the
// other (see announced). They are checked and kept, nothing is replaced yet: the answer
// names what would be, and …/apply does it.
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
	// than "the list is being worked on". Both are held only while the files arrive.
	if err := s.jobs.start(jobRestore, "", s.now()); err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return
	}
	defer func() { s.jobs.finish(s.now(), nil) }()
	c, ok := s.claim(w, r)
	if !ok {
		return
	}
	defer c.Finish(false)
	s.pending.discard("") // a new upload replaces the one that waits

	files, err := announced(r.URL.Query())
	if err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	dir := s.ACDir()
	if err := backup.CheckSpace(dir, s.Free); err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	if r.ContentLength > backup.MaxUpload {
		s.fail(w, r, http.StatusRequestEntityTooLarge, tooBig())
		return
	}
	body := http.MaxBytesReader(w, r.Body, backup.MaxUpload)
	var uploads []backup.Upload
	defer func() {
		for _, u := range uploads {
			os.Remove(u.Path) // used up by now, unless receiving failed
		}
	}()
	for i, f := range files {
		u := backup.Upload{Path: backup.UploadPath(dir, i), Name: f.name}
		uploads = append(uploads, u)
		if err := receive(u.Path, body, f.size); err != nil {
			if err.Error() == "http: request body too large" {
				s.fail(w, r, http.StatusRequestEntityTooLarge, tooBig())
				return
			}
			s.fail(w, r, http.StatusUnprocessableEntity, i18n.E("err.reflist.upload", "error", err.Error()))
			return
		}
	}
	// The body must end where the announced sizes do.
	if n, _ := body.Read(make([]byte, 1)); n != 0 {
		s.fail(w, r, http.StatusUnprocessableEntity, i18n.E("err.web.bad_input"))
		return
	}
	prepared, err := backup.PrepareRestore(r.Context(), uploads, dir, s.Free)
	if err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	id, err := s.pending.keep(prepared, s.now())
	if err != nil {
		prepared.Discard()
		s.fail(w, r, http.StatusInternalServerError, i18n.E("err.restore.write", "error", err.Error()))
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "id": id, "replaces": prepared.Replaces()})
}

type restoreID struct {
	ID string `json:"id"`
}

// restoreApply serves POST /api/backup/restore/apply {"id"}: replace with what was uploaded.
func (s *Server) restoreApply(w http.ResponseWriter, r *http.Request) {
	var req restoreID
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.Restore == nil || s.RefList == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return
	}
	// While another job runs, the upload keeps waiting.
	if err := s.jobs.start(jobRestore, "", s.now()); err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return
	}
	defer func() { s.jobs.finish(s.now(), nil) }()
	c, ok := s.claim(w, r)
	if !ok {
		return
	}
	apply := false // evaluate the overflights again with the aircraft data
	defer func() { c.Finish(apply) }()
	files := s.pending.take(req.ID, s.now())
	if files == nil {
		s.fail(w, r, http.StatusGone, i18n.E("err.restore.expired"))
		return
	}
	// Only new aircraft data asks for that: overflights of another Pi would lose what is
	// known about aircraft this one has never seen.
	again := files.Has(backup.KindAircraft) || files.Has(backup.KindList)
	err := s.Restore(files, c.Restore)
	s.statsCache.clear() // also after a failure: the databases were reopened
	if err != nil {
		files.Discard()
		code := http.StatusUnprocessableEntity
		if errors.Is(err, store.ErrNoDB) {
			code = http.StatusServiceUnavailable
		}
		s.fail(w, r, code, err)
		return
	}
	apply = again
	writeJSON(w, map[string]interface{}{"ok": true})
}

// restoreCancel serves POST /api/backup/restore/cancel {"id"}: forget the upload.
func (s *Server) restoreCancel(w http.ResponseWriter, r *http.Request) {
	var req restoreID
	if !s.postJSON(w, r, &req) {
		return
	}
	if req.ID != "" {
		s.pending.discard(req.ID)
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

// receive writes size bytes of src (-1 = all of it) to a new file at path.
func receive(path string, src io.Reader, size int64) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if size < 0 {
		_, err = io.Copy(f, src)
	} else if _, err = io.CopyN(f, src, size); err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
