package reflist

// The Manager holds the loaded list and runs one job at a time in the background: loading
// from an address or an upload, or removing (SPEC 3a).

import (
	"context"
	"errors"
	"fmt"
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
	PhaseHeld     = "held"  // no work on the list: databases are being uploaded, replaced or cleared (claim.go)
)

// ErrBusy refuses a job while another one is running.
var ErrBusy = i18n.E("err.reflist.busy")

// ErrNotLoaded means there is no list.
var ErrNotLoaded = i18n.E("err.reflist.not_loaded")

// Job is the state of the running job, or of the last one.
type Job struct {
	Running bool
	Phase   string
	Part    int // address being loaded (1-based) of Parts, 0 = not a load from addresses
	Parts   int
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

// ID tells one loaded list from another; "" = none.
func (s State) ID() string {
	if !s.Loaded {
		return ""
	}
	return fmt.Sprintf("%d/%d", s.Origin.TimeMs(), s.Origin.Entries)
}

// Options configure a Manager.
type Options struct {
	// Dir is the data folder (the one with aircraft.db); it is asked before every job.
	Dir func() string
	// Free reports the free bytes in a folder; nil = not checked.
	Free func(dir string) (uint64, error)
	// Changed is called after a list was installed (loaded = true) or removed, while the
	// job still counts as running. It is never called with a lock of the Manager held.
	// The context ends when the service stops.
	Changed func(ctx context.Context, loaded bool)
	Logf    func(format string, args ...interface{}) // optional

	maxBytes int64         // tests; 0 = MaxBytes
	stall    time.Duration // tests; 0 = stallTimeout
	deleting func()        // tests; called before the file of a list is deleted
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

// CopyTo copies the loaded list to a new file at dst. A list never changes after it was
// built, and an open file stays readable when it is replaced or deleted: copying needs no lock,
// which every lookup would wait for.
func (m *Manager) CopyTo(dst string) error {
	m.listMu.RLock()
	if m.list == nil {
		m.listMu.RUnlock()
		if _, err := Open(filepath.Join(m.opt.Dir(), FileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err // there is one, but it is damaged
		}
		return ErrNotLoaded
	}
	src, err := os.Open(m.path)
	m.listMu.RUnlock()
	if err == nil {
		defer src.Close()
		err = copyList(src, dst)
	}
	if err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	return nil
}

func copyList(src io.Reader, to string) error {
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
func (m *Manager) LoadURL(address string) error { return m.LoadURLs([]string{address}) }

// MaxAddresses is the number of addresses a list can be built from.
const MaxAddresses = 3

// LoadURLs starts loading a list from up to MaxAddresses addresses, in order of precedence.
// All are downloaded completely before the list is built; if one fails the old list stays.
func (m *Manager) LoadURLs(addresses []string) error {
	if len(addresses) == 0 || len(addresses) > MaxAddresses {
		return i18n.E("err.cfg.reflist_urls", "max", MaxAddresses)
	}
	for _, a := range addresses {
		if err := CheckAddress(a); err != nil {
			return err
		}
	}
	if err := m.begin(PhaseDownload); err != nil {
		return err
	}
	m.run("load", func() error {
		dir := m.opt.Dir()
		if err := m.checkSpace(dir); err != nil {
			return err
		}
		n := len(addresses)
		files := make([]source, n)
		for i, a := range addresses {
			files[i] = source{path: filepath.Join(dir, fmt.Sprintf("reflist-download-%d.part", i+1)), name: a}
		}
		defer func() {
			for _, f := range files {
				os.Remove(f.path)
			}
		}()
		for i, f := range files {
			if n > 1 {
				m.setPart(i+1, n)
			}
			m.phase(PhaseDownload, 0)
			if err := m.download(f.name, f.path); err != nil {
				return namedSource(err, f.name, n)
			}
		}
		return m.install(dir, files)
	})
	return nil
}

// source is a downloaded or uploaded file waiting to be imported.
type source struct{ path, name string }

func (m *Manager) setPart(part, parts int) {
	m.mu.Lock()
	m.job.Part, m.job.Parts = part, parts
	m.mu.Unlock()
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
		return m.install(dir, []source{{part, sourceName(name)}})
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
	old, path := m.list, m.path
	m.list = nil
	m.listMu.Unlock()
	var err error
	if old == nil {
		// A damaged file is not open but must be removable too.
		path = filepath.Join(m.opt.Dir(), FileName)
		if _, e := os.Stat(path); e != nil {
			err = ErrNotLoaded
		}
	}
	if err == nil {
		// Without the lock: the card can take seconds, and every lookup would wait.
		if m.opt.deleting != nil {
			m.opt.deleting()
		}
		if e := removeDB(path); e != nil {
			err = i18n.E("err.reflist.write", "error", e.Error())
			m.listMu.Lock()
			m.list = old
			m.listMu.Unlock()
		} else if old != nil {
			old.Close()
		}
	}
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
		m.opt.Changed(m.ctx, loaded)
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

// install builds a list from the files and puts it in place of the old one.
// Until the new file is complete, the old list stays.
func (m *Manager) install(dir string, files []source) (err error) {
	srcs := make([]Source, len(files))
	var size int64
	for i, f := range files {
		file, err := os.Open(f.path)
		if err != nil {
			return i18n.E("err.reflist.write", "error", err.Error())
		}
		defer file.Close()
		if st, err := file.Stat(); err == nil {
			size += st.Size()
		}
		srcs[i] = Source{Name: f.name, R: file}
	}
	m.setPart(0, 0)
	m.phase(PhaseImport, size)
	part, final := filepath.Join(dir, PartName), filepath.Join(dir, FileName)
	defer func() {
		if err != nil {
			removeDB(part)
		}
	}()
	_, err = Build(m.ctx, srcs, part, time.Now().UnixMilli(), importPause, m.progress)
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
	if err := os.Rename(part, final); err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	l, err := Open(final)
	if err != nil {
		return err
	}
	m.listMu.Lock()
	old := m.list
	m.list, m.path = l, final
	m.listMu.Unlock()
	if old != nil {
		old.Close() // frees the space of the old file, which can take seconds
	}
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
