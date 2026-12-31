package web

// Clearing the databases and restoring a backup (SPEC 8). Both release files that the next start of the service
// exchanges (internal/backup), and end the service. Each of them takes the job slot of the aircraft list: none
// runs while a list is imported, and no import starts meanwhile.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"adsbwatch/internal/safe"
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

// begin takes the slot of the backup jobs and that of the aircraft list for replacing files; nothing else
// touches them then. It answers the request itself if one is taken. end gives them back, unless the service
// ends now, which then replaces files: no other job may start meanwhile.
func (s *Server) begin(w http.ResponseWriter, r *http.Request) (end func(restarting bool), ok bool) {
	if s.RefList == nil || s.Paths == nil || s.Restart == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return nil, false
	}
	if err := s.jobs.start(jobRestore, "", s.now()); err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return nil, false
	}
	c, ok := s.claim(w, r)
	if !ok {
		s.jobs.finish(s.now(), nil)
		return nil, false
	}
	return func(restarting bool) {
		c.Finish(false)
		if !restarting {
			s.jobs.finish(s.now(), nil)
		}
	}, true
}

// restart ends the service, whose next start exchanges the files. The page asks /api/backup/job until another
// process answers.
func (s *Server) restart(w http.ResponseWriter, kinds []backup.Kind, cleared bool) {
	s.Restart(kinds, cleared)
	writeJSON(w, map[string]interface{}{"ok": true, "boot_ms": s.Started.UnixMilli()})
}

// clearOne serves the clear actions: an empty database takes the place of the one of kind.
func (s *Server) clearOne(kind backup.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !s.postJSON(w, r, &req) {
			return
		}
		end, ok := s.begin(w, r)
		if !ok {
			return
		}
		restarting := false
		defer func() { end(restarting) }()
		s.pending.discard("") // its files would be taken for a part of this
		if err := backup.ReleaseEmpty(s.Paths(), kind); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err)
			return
		}
		restarting = true
		s.restart(w, []backup.Kind{kind}, true)
	}
}

// restoreKeep is how long a checked upload waits for its confirmation; the time of a download does not count.
const restoreKeep = 15 * time.Minute

// pendingRestore is the one upload that is being checked or waits for "Replace".
type pendingRestore struct {
	mu      sync.Mutex
	id      string
	cancel  context.CancelFunc // ends the check, nil = none is running
	files   *backup.Prepared   // nil = nothing waits
	expires time.Time
	timer   *time.Timer
	held    bool // a download runs, see hold
}

func newID() (string, error) {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// checking notes that the upload id is being checked.
func (p *pendingRestore) checking(id string, cancel context.CancelFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drop()
	p.id, p.cancel = id, cancel
}

// checked stores the files of the upload id (nil if the check failed).
func (p *pendingRestore) checked(id string, files *backup.Prepared, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.id != id {
		if files != nil {
			files.Discard()
		}
		return
	}
	p.cancel = nil
	if files == nil {
		return
	}
	p.files = files
	p.keep(now)
}

// keep starts the time of what waits; the caller holds mu.
func (p *pendingRestore) keep(now time.Time) {
	id := p.id
	p.expires = now.Add(restoreKeep)
	p.timer = time.AfterFunc(restoreKeep, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.id == id && !p.held {
			p.drop()
		}
	})
}

// hold keeps what waits while a backup is downloaded ("Download backup first"), which can take longer than
// restoreKeep. The time starts anew when release is called.
func (p *pendingRestore) hold() (release func(now time.Time)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = true
	return func(now time.Time) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.held = false
		if p.files != nil {
			p.timer.Stop()
			p.keep(now)
		}
	}
}

// waiting says what the checked upload id would replace; nil if it does not wait.
func (p *pendingRestore) waiting(id string) []backup.Kind {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil || id != p.id {
		return nil
	}
	return p.files.Replaces()
}

// any reports whether an upload waits for "Replace".
func (p *pendingRestore) any() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.files != nil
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

// discard drops the upload with this id, or whatever waits if id is ""; a check of it ends.
func (p *pendingRestore) discard(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id == "" || id == p.id {
		if p.cancel != nil {
			p.cancel()
			p.id = "" // should it still come to its end, its files are not kept
		}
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

// incoming is one file of an upload.
type incoming struct {
	name string
	size int64
}

// announced reads and checks the files named in the query (?size=…&name=… per file, in the
// order of the body) and that there is room for them. The body has length bytes; without a size it is
// one file.
func (s *Server) announced(q url.Values, length int64) ([]incoming, error) {
	sizes, names := q["size"], q["name"]
	if len(sizes) == 0 {
		sizes, names = []string{strconv.FormatInt(length, 10)}, []string{q.Get("name")}
	}
	if len(sizes) > backup.MaxFiles {
		return nil, i18n.E("err.restore.too_many", "n", len(sizes))
	}
	if len(names) != len(sizes) {
		return nil, i18n.E("err.web.bad_input")
	}
	var out []incoming
	left, need := length, uint64(0)
	for i, name := range names {
		n, err := strconv.ParseInt(sizes[i], 10, 64)
		if err != nil || n < 0 || n > left {
			return nil, i18n.E("err.web.bad_input")
		}
		if !restorable(name) && (name != "" || q.Has("size")) {
			return nil, i18n.E("err.restore.type", "name", name)
		}
		left -= n
		need += uint64(n)
		if ext := strings.ToLower(filepath.Ext(name)); ext == ".zip" || ext == "" { // is unpacked beside itself
			need += uint64(n)
		}
		out = append(out, incoming{name, n})
	}
	if left != 0 {
		return nil, i18n.E("err.web.bad_input")
	}
	return out, backup.CheckSpace(s.Paths().Dir(), s.Free, need)
}

// restoreCheck serves GET /api/backup/restore/check?size=…&name=…: whether these files could be sent. The
// page asks before it sends them, since a browser does not show the answer to an upload that is refused
// while it still sends.
func (s *Server) restoreCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Restart == nil || s.Paths == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return
	}
	q, sum := r.URL.Query(), int64(0)
	for _, size := range q["size"] {
		n, _ := strconv.ParseInt(size, 10, 64)
		sum += n
	}
	if _, err := s.announced(q, sum); err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func restorable(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".db", ".json":
		return true
	}
	return false
}

// backupRestore serves POST /api/backup/restore; the body holds the files one after the
// other (see announced). The answer comes when they have arrived. They are then checked in the background,
// which can take many minutes: /api/backup/job?token=<id> says when that is over and what would be replaced,
// …/cancel ends it and …/apply replaces.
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
	if s.Restart == nil || s.RefList == nil || s.Paths == nil {
		s.fail(w, r, http.StatusNotFound, i18n.E("err.web.not_available"))
		return
	}
	id, err := newID()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, i18n.E("err.restore.write", "error", err.Error()))
		return
	}
	// The backup job slot first: a running download answers "already running" rather
	// than "the list is being worked on". The list is free again once the files are here.
	if err := s.jobs.start(jobRestore, id, s.now()); err != nil {
		s.fail(w, r, http.StatusConflict, err)
		return
	}
	var jobErr error = i18n.E("err.restore.cancelled")
	checking := false
	defer func() {
		if !checking {
			s.jobs.finish(s.now(), jobErr)
		}
	}()
	c, ok := s.claim(w, r)
	if !ok {
		return
	}
	defer c.Finish(false)
	s.pending.discard("") // a new upload replaces the one that waits

	refuse := func(err error) {
		jobErr = err
		s.fail(w, r, http.StatusUnprocessableEntity, err)
	}
	files, err := s.announced(r.URL.Query(), r.ContentLength)
	if err != nil {
		refuse(err)
		return
	}
	paths := s.Paths()
	var uploads []backup.Upload
	for i, f := range files {
		u := backup.Upload{Path: backup.UploadPath(paths.Dir(), i), Name: f.name}
		uploads = append(uploads, u)
		if err := receive(u.Path, r.Body, f.size); err != nil {
			for _, u := range uploads {
				os.Remove(u.Path)
			}
			refuse(i18n.E("err.reflist.upload", "error", err.Error()))
			return
		}
	}
	base := s.Ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	s.pending.checking(id, cancel)
	checking = true
	safe.Go("check of a backup", func() {
		defer cancel()
		var prepared *backup.Prepared
		err := jobErr
		defer func() {
			s.pending.checked(id, prepared, s.now())
			s.jobs.finish(s.now(), err)
		}()
		prepared, err = backup.PrepareRestore(ctx, uploads, paths, s.Free, s.Config.Import)
	})
	writeJSON(w, map[string]interface{}{"ok": true, "id": id})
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
	// While another job runs, the upload keeps waiting.
	end, ok := s.begin(w, r)
	if !ok {
		return
	}
	restarting := false
	defer func() { end(restarting) }()
	files := s.pending.take(req.ID, s.now())
	if files == nil {
		s.fail(w, r, http.StatusGone, i18n.E("err.restore.expired"))
		return
	}
	kinds := files.Replaces()
	if err := files.Release(s.Config.Import); err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, err)
		return
	}
	restarting = true
	s.restart(w, kinds, false)
}

// restoreCancel serves POST /api/backup/restore/cancel {"id"}: forget the upload, also while it is checked.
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

// receive writes size bytes of src to a new file at path.
func receive(path string, src io.Reader, size int64) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = io.CopyN(f, src, size); err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
