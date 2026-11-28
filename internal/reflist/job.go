package reflist

// The Manager holds the loaded list and runs one job at a time in the background: loading
// from an address or an upload, or removing (SPEC 3a).

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
)

const (
	// MinFreeBytes must be free in the data folder before a list is loaded.
	MinFreeBytes = 1 << 30

	maxRedirects  = 5
	dialTimeout   = 30 * time.Second
	stallTimeout  = 60 * time.Second
	importPause   = 50 * time.Millisecond
	maxSourceName = 200
	maxURLLen     = 2048
)

// Phases of a job.
const (
	PhaseDownload = "download" // fetching from the address or receiving the upload
	PhaseImport   = "import"
	PhaseApply    = "apply" // bringing the known aircraft in line
)

// ErrBusy refuses a job while another one is running.
var ErrBusy = i18n.E("err.reflist.busy")

// ErrNotLoaded means there is no list.
var ErrNotLoaded = i18n.E("err.reflist.not_loaded")

// Job is the state of the running job, or of the last one.
type Job struct {
	Running bool
	Phase   string
	Done    int64 // bytes of the current phase
	Total   int64 // 0 = unknown
	Err     error // why the last job failed
}

// State is the loaded list and the job.
type State struct {
	Loaded bool
	Origin Origin
	Job    Job
}

// Options configure a Manager.
type Options struct {
	// Dir is the data folder (the one with aircraft.db); it is asked before every job.
	Dir func() string
	// Free reports the free bytes in a folder; nil = not checked.
	Free func(dir string) (uint64, error)
	// Moving is called before Follow switches to another folder, so that the aircraft
	// database gets there first; optional. Called without a lock of the Manager held.
	Moving func()
	// Changed is called after a list was installed (loaded = true) or removed, while the
	// job still counts as running. It is never called with a lock of the Manager held.
	Changed func(loaded bool)
	Logf    func(format string, args ...interface{}) // optional

	maxBytes int64         // tests; 0 = MaxBytes
	stall    time.Duration // tests; 0 = stallTimeout
}

// Manager is safe for concurrent use.
type Manager struct {
	opt    Options
	client *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	listMu sync.RWMutex // list and path; held only briefly
	list   *List
	path   string // file of list

	damaged string // file Follow could not open; not tried again

	mu  sync.Mutex
	job Job
}

// NewManager creates a Manager without a list; OpenExisting opens a stored one.
func NewManager(o Options) *Manager {
	if o.maxBytes == 0 {
		o.maxBytes = MaxBytes
	}
	if o.stall == 0 {
		o.stall = stallTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: dialTimeout}).DialContext
	tr.TLSHandshakeTimeout = dialTimeout
	tr.ResponseHeaderTimeout = dialTimeout
	return &Manager{opt: o, ctx: ctx, cancel: cancel, client: &http.Client{Transport: tr,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return i18n.E("err.reflist.redirects")
			}
			return checkURL(r.URL)
		}}}
}

func checkURL(u *url.URL) error {
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return i18n.E("err.reflist.url")
	}
	return nil
}

// CheckAddress says whether a list can be loaded from raw.
func CheckAddress(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxURLLen {
		return i18n.E("err.reflist.url")
	}
	return checkURL(u)
}

func (m *Manager) logf(f string, a ...interface{}) {
	if m.opt.Logf != nil {
		m.opt.Logf(f, a...)
	}
}

// OpenExisting removes what an interrupted import left behind and opens the stored list,
// if there is one. It does not call Changed.
func (m *Manager) OpenExisting() error {
	dir := m.opt.Dir()
	if err := CleanParts(dir); err != nil {
		m.logf("aircraft list: %v", err)
	}
	p := filepath.Join(dir, FileName)
	l, err := Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		m.mu.Lock()
		m.job.Err = err // shown in the settings
		m.mu.Unlock()
		return err
	}
	m.listMu.Lock()
	m.list, m.path = l, p
	m.listMu.Unlock()
	return nil
}

// moveNeeded says where the list belongs now and whether Follow has something to do.
func (m *Manager) moveNeeded() (want string, needed bool) {
	dir := m.opt.Dir()
	want = filepath.Join(dir, FileName)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return want, false // e.g. the drive is not there (yet)
	}
	m.listMu.RLock()
	defer m.listMu.RUnlock()
	if m.list != nil {
		return want, m.path != want
	}
	_, err := os.Stat(want)
	return want, err == nil && want != m.damaged
}

// Follow keeps the list next to aircraft.db when the data folder changes (SPEC 3a): a
// list already in the new folder counts and is never overwritten, otherwise the loaded
// one is copied there. It also opens a list in a folder that was not reachable before.
// Call it after a settings change and now and then. While a job runs it does nothing.
func (m *Manager) Follow() {
	if _, needed := m.moveNeeded(); !needed || m.begin(PhaseApply) != nil {
		return
	}
	err := m.follow()
	if err != nil {
		m.logf("aircraft list: %s", i18n.Unpack(i18n.Default, i18n.Pack(err)))
	}
	m.finish(err)
}

func (m *Manager) follow() error {
	want, needed := m.moveNeeded() // again, now that no job can interfere
	if !needed {
		return nil
	}
	if m.opt.Moving != nil {
		m.opt.Moving()
	}
	_, err := os.Stat(want)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		m.listMu.RLock()
		from := m.path
		m.listMu.RUnlock()
		part := filepath.Join(filepath.Dir(want), PartName)
		if err := m.copyList(from, part); err != nil {
			os.Remove(part)
			return i18n.E("err.reflist.write", "error", err.Error())
		}
		if err := m.replace(part, want); err != nil {
			return err
		}
	case err != nil:
		return i18n.E("err.reflist.write", "error", err.Error())
	default:
		l, err := Open(want)
		m.listMu.Lock()
		if m.list != nil {
			m.list.Close() // it belongs to the old folder
		}
		m.list, m.path = l, want // l is nil if err != nil
		if err != nil {
			m.damaged = want
		}
		m.listMu.Unlock()
		if err != nil {
			return err
		}
	}
	m.changed(true)
	return nil
}

func (m *Manager) copyList(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := removeDB(to); err != nil {
		return err
	}
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}

// Close stops a running job, waits for it and closes the list.
func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel() // under mu: no job starts afterwards
	m.mu.Unlock()
	m.wg.Wait()
	m.listMu.Lock()
	defer m.listMu.Unlock()
	if m.list != nil {
		m.list.Close()
		m.list = nil
	}
}

// Wait blocks until no job is running.
func (m *Manager) Wait() { m.wg.Wait() }

// Lookup returns the entry for a lower-case hex address from the loaded list.
func (m *Manager) Lookup(hex string) (Entry, bool) {
	m.listMu.RLock()
	defer m.listMu.RUnlock()
	if m.list == nil {
		return Entry{}, false
	}
	return m.list.Lookup(hex)
}

// State returns the loaded list and the job.
func (m *Manager) State() State {
	var s State
	m.listMu.RLock()
	if m.list != nil {
		s.Loaded, s.Origin = true, m.list.Origin()
	}
	m.listMu.RUnlock()
	m.mu.Lock()
	s.Job = m.job
	m.mu.Unlock()
	return s
}

// Snapshot opens the loaded list a second time, for an export: a slow download must not
// block the lookups, and it stays complete if the list is replaced meanwhile. The caller
// closes it.
func (m *Manager) Snapshot() (*List, error) {
	m.listMu.RLock()
	defer m.listMu.RUnlock()
	if m.list == nil {
		return nil, ErrNotLoaded
	}
	return Open(m.path)
}

// begin claims the job slot.
func (m *Manager) begin(phase string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job.Running || m.ctx.Err() != nil {
		return ErrBusy
	}
	m.job = Job{Running: true, Phase: phase}
	m.wg.Add(1)
	return nil
}

func (m *Manager) finish(err error) {
	m.mu.Lock()
	m.job = Job{Err: err}
	m.mu.Unlock()
	m.wg.Done()
}

func (m *Manager) phase(name string, total int64) {
	m.mu.Lock()
	m.job.Phase, m.job.Done, m.job.Total = name, 0, total
	m.mu.Unlock()
}

func (m *Manager) progress(done int64) {
	m.mu.Lock()
	m.job.Done = done
	m.mu.Unlock()
}

// run runs a claimed job in the background.
func (m *Manager) run(what string, fn func() error) {
	go func() {
		err := errors.New("unexpected error") // stays if fn panics
		defer func() { m.finish(err) }()
		safe.Do("aircraft list", func() { err = fn() })
		if err != nil {
			m.logf("aircraft list: %s failed: %v", what, i18n.Unpack(i18n.Default, i18n.Pack(err)))
		}
	}()
}

// LoadURL starts loading a list from an http or https address.
func (m *Manager) LoadURL(address string) error {
	if err := CheckAddress(address); err != nil {
		return err
	}
	if err := m.begin(PhaseDownload); err != nil {
		return err
	}
	m.run("load", func() error {
		dir := m.opt.Dir()
		if err := m.checkSpace(dir); err != nil {
			return err
		}
		part := filepath.Join(dir, DownloadPartName)
		defer os.Remove(part)
		if err := m.download(address, part); err != nil {
			return err
		}
		return m.install(dir, part, address)
	})
	return nil
}

// Upload receives a list from src (size < 0 = unknown), then imports it in the
// background. The returned error is about receiving; the import reports through State.
func (m *Manager) Upload(name string, src io.Reader, size int64) (err error) {
	if err := m.begin(PhaseDownload); err != nil {
		return err
	}
	dir := m.opt.Dir()
	part := filepath.Join(dir, DownloadPartName)
	received := false
	defer func() {
		if !received {
			os.Remove(part)
			m.finish(err)
		}
	}()
	if err = m.checkSpace(dir); err != nil {
		return err
	}
	if size > m.opt.maxBytes {
		return i18n.E("err.reflist.file_too_large", "mb", m.opt.maxBytes>>20)
	}
	if size > 0 {
		m.phase(PhaseDownload, size)
	}
	if err = m.save(src, part, "err.reflist.upload"); err != nil {
		return err
	}
	received = true
	m.run("import", func() error {
		defer os.Remove(part)
		return m.install(dir, part, sourceName(name))
	})
	return nil
}

// Remove starts removing the list: the file is deleted, then Changed brings the aircraft
// data back to what it was without a list.
func (m *Manager) Remove() error {
	if err := m.begin(PhaseApply); err != nil {
		return err
	}
	m.listMu.Lock()
	var err error
	if m.list == nil {
		// A damaged file is not open but must be removable too.
		m.path = filepath.Join(m.opt.Dir(), FileName)
		if _, e := os.Stat(m.path); e != nil {
			err = ErrNotLoaded
		}
	}
	if err == nil {
		if e := removeDB(m.path); e != nil {
			err = i18n.E("err.reflist.write", "error", e.Error())
		} else if m.list != nil {
			m.list.Close()
			m.list = nil
		}
	}
	m.listMu.Unlock()
	if err != nil {
		m.finish(err)
		return err
	}
	m.run("remove", func() error {
		m.changed(false)
		return nil
	})
	return nil
}

func (m *Manager) changed(loaded bool) {
	if m.opt.Changed != nil {
		m.opt.Changed(loaded)
	}
}

func (m *Manager) checkSpace(dir string) error {
	if m.opt.Free == nil {
		return nil
	}
	free, err := m.opt.Free(dir)
	if err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	if free < MinFreeBytes {
		return i18n.E("err.reflist.no_space", "free", free>>20)
	}
	return nil
}

// stallReader cancels a download that sends nothing for too long.
type stallReader struct {
	r     io.Reader
	timer *time.Timer
	after time.Duration
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(s.after)
	}
	return n, err
}

func (m *Manager) download(address, part string) error {
	ctx, cancel := context.WithCancel(m.ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return i18n.E("err.reflist.url")
	}
	req.Header.Set("User-Agent", "ADSBWatch")
	resp, err := m.client.Do(req)
	if err != nil {
		var ie *i18n.Error // from CheckRedirect
		if errors.As(err, &ie) {
			return ie
		}
		return i18n.E("err.reflist.download", "error", err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return i18n.E("err.reflist.http_status", "status", resp.StatusCode)
	}
	if resp.ContentLength > m.opt.maxBytes {
		return i18n.E("err.reflist.file_too_large", "mb", m.opt.maxBytes>>20)
	}
	if resp.ContentLength > 0 {
		m.phase(PhaseDownload, resp.ContentLength)
	}
	stalled := time.AfterFunc(m.opt.stall, cancel)
	err = m.save(&stallReader{r: resp.Body, timer: stalled, after: m.opt.stall}, part, "err.reflist.download")
	if !stalled.Stop() && err != nil && m.ctx.Err() == nil {
		return i18n.E("err.reflist.stalled", "seconds", int(m.opt.stall.Seconds()))
	}
	return err
}

// readError keeps apart where a copy failed.
type readError struct{ error }

type sourceReader struct{ r io.Reader }

func (s sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		err = readError{err}
	}
	return n, err
}

type progressWriter struct {
	w    io.Writer
	n    int64
	tell func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n += int64(n)
	p.tell(p.n)
	return n, err
}

// save writes src to a new file at part, at most maxBytes. readKey is the message for a
// failure of src; other failures are about writing.
func (m *Manager) save(src io.Reader, part, readKey string) error {
	if err := os.Remove(part); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	n, err := io.Copy(&progressWriter{w: f, tell: m.progress},
		io.LimitReader(sourceReader{src}, m.opt.maxBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	var re readError
	switch {
	case errors.As(err, &re):
		return i18n.E(readKey, "error", re.Error())
	case err != nil:
		return i18n.E("err.reflist.write", "error", err.Error())
	case n > m.opt.maxBytes:
		return i18n.E("err.reflist.file_too_large", "mb", m.opt.maxBytes>>20)
	}
	return nil
}

// install builds a list from the file at srcPath and puts it in place of the old one.
// Until the new file is complete, the old list stays.
func (m *Manager) install(dir, srcPath, source string) (err error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	defer src.Close()
	var size int64
	if st, err := src.Stat(); err == nil {
		size = st.Size()
	}
	m.phase(PhaseImport, size)
	part, final := filepath.Join(dir, PartName), filepath.Join(dir, FileName)
	defer func() {
		if err != nil {
			removeDB(part)
		}
	}()
	_, err = Build(m.ctx, src, part, Origin{Source: source, TimeMs: time.Now().UnixMilli()}, importPause, m.progress)
	if err != nil {
		var ie *i18n.Error
		if errors.As(err, &ie) {
			return err
		}
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	check, err := Open(part)
	if err != nil {
		return err
	}
	check.Close()
	if err := m.replace(part, final); err != nil {
		return err
	}
	m.phase(PhaseApply, 0)
	m.changed(true)
	return nil
}

func (m *Manager) replace(part, final string) error {
	m.listMu.Lock()
	defer m.listMu.Unlock()
	if err := os.Rename(part, final); err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	l, err := Open(final)
	if err != nil {
		return err
	}
	if m.list != nil {
		m.list.Close()
	}
	m.list, m.path = l, final
	return nil
}

// sourceName is the file name of an upload as it is stored and shown.
func sourceName(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > maxSourceName {
		name = string(r[:maxSourceName])
	}
	if name == "" {
		return "upload.csv"
	}
	return name
}
