package reflist

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

const (
	goodList   = "hex;registration;type_code\nf00001;ZZ-AAA;A320\nf00002;ZZ-BBB;B738\n"
	brokenList = "hex;registration\nzz;1\nyy;2\nf00003;ZZ-CCC\n"
)

type jobFixture struct {
	*Manager
	dir     string
	loaded  atomic.Int32 // calls of Changed(true)
	removed atomic.Int32
}

func newFixture(t *testing.T, o Options) *jobFixture {
	t.Helper()
	f := &jobFixture{dir: t.TempDir()}
	o.Dir = func() string { return f.dir }
	o.Changed = func(loaded bool) {
		f.State() // must not deadlock
		f.Lookup("f00001")
		if loaded {
			f.loaded.Add(1)
		} else {
			f.removed.Add(1)
		}
	}
	f.Manager = NewManager(o)
	t.Cleanup(f.Close)
	return f
}

func errKey(err error) string {
	var e *i18n.Error
	if errors.As(err, &e) {
		return e.Key
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// noParts fails if an import left a temporary file behind.
func noParts(t *testing.T, dir string) {
	t.Helper()
	for _, n := range []string{PartName, DownloadPartName} {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s left behind", n)
		}
	}
}

func listServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	text := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, s) }
	}
	mux.HandleFunc("/good.csv", text(goodList))
	mux.HandleFunc("/broken.csv", text(brokenList))
	mux.HandleFunc("/big.csv", text(strings.Repeat("x", 2000)))
	mux.HandleFunc("/big-chunked.csv", func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 4; i++ {
			io.WriteString(w, strings.Repeat("x", 500))
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/stall.csv", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hex;registration\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	redirect := func(to string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) }
	}
	mux.HandleFunc("/moved", redirect("/good.csv"))
	mux.HandleFunc("/to-file", redirect("file:///etc/hosts"))
	mux.HandleFunc("/loop", redirect("/loop"))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestJobLoadURL(t *testing.T) {
	srv := listServer(t)
	f := newFixture(t, Options{maxBytes: 1000, stall: 300 * time.Millisecond})
	load := func(path string) State {
		t.Helper()
		if err := f.LoadURL(srv.URL + path); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		f.Wait()
		return f.State()
	}
	s := load("/moved")
	if s.Job.Err != nil || s.Job.Running || !s.Loaded || s.Origin.Entries != 2 || s.Origin.Source != srv.URL+"/moved" {
		t.Fatalf("redirect: %+v", s)
	}
	for path, want := range map[string]string{
		"/to-file":         "err.reflist.url",
		"/loop":            "err.reflist.redirects",
		"/missing":         "err.reflist.http_status",
		"/big.csv":         "err.reflist.file_too_large",
		"/big-chunked.csv": "err.reflist.file_too_large",
		"/stall.csv":       "err.reflist.stalled",
		"/broken.csv":      "err.reflist.mostly_invalid",
	} {
		s := load(path)
		if got := errKey(s.Job.Err); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
		// the old list stays
		if e, ok := f.Lookup("f00001"); !s.Loaded || !ok || e.Registration != "ZZ-AAA" {
			t.Errorf("%s: old list gone", path)
		}
		noParts(t, f.dir)
	}
	if n := f.loaded.Load(); n != 1 {
		t.Errorf("Changed(true) called %d times", n)
	}
	for _, bad := range []string{"ftp://example.com/a.csv", "file:///etc/hosts", "example.com/a.csv", "", "http://"} {
		if got := errKey(f.LoadURL(bad)); got != "err.reflist.url" {
			t.Errorf("%q: %q", bad, got)
		}
	}
}

func TestJobUploadRemoveAndReopen(t *testing.T) {
	f := newFixture(t, Options{})
	if err := f.Upload("../x/my\x01 list.csv", strings.NewReader(goodList), int64(len(goodList))); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if s := f.State(); !s.Loaded || s.Origin.Source != "my list.csv" || s.Job.Err != nil {
		t.Fatalf("upload: %+v", s)
	}
	noParts(t, f.dir)

	// what an interrupted import left is removed at the next start, the list is opened
	os.WriteFile(filepath.Join(f.dir, PartName), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(f.dir, DownloadPartName), []byte("x"), 0o600)
	other := NewManager(Options{Dir: func() string { return f.dir }})
	defer other.Close()
	if err := other.OpenExisting(); err != nil || !other.State().Loaded {
		t.Fatalf("reopen: %v", err)
	}
	noParts(t, f.dir)

	// an export stays complete while the list is removed
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if _, ok := f.Lookup("f00001"); ok || f.State().Loaded || f.removed.Load() != 1 {
		t.Fatal("not removed")
	}
	if _, err := os.Stat(filepath.Join(f.dir, FileName)); !os.IsNotExist(err) {
		t.Fatal("file still there")
	}
	var out strings.Builder
	if err := snap.Export(&out); err != nil || out.Len() == 0 {
		t.Fatalf("export of the snapshot: %v", err)
	}
	if _, err := f.Snapshot(); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("snapshot without list: %v", err)
	}
	if err := f.Remove(); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("second remove: %v", err)
	}
}

func TestJobDamagedListCanBeRemoved(t *testing.T) {
	f := newFixture(t, Options{})
	os.WriteFile(filepath.Join(f.dir, FileName), []byte("not a database"), 0o600)
	if err := f.OpenExisting(); errKey(err) != "err.reflist.damaged" {
		t.Fatalf("open: %v", err)
	}
	if s := f.State(); s.Loaded || errKey(s.Job.Err) != "err.reflist.damaged" {
		t.Fatalf("%+v", s)
	}
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if s := f.State(); s.Job.Err != nil {
		t.Fatalf("%+v", s)
	}
}

func TestJobBusyAndClose(t *testing.T) {
	srv := listServer(t)
	f := newFixture(t, Options{})
	if err := f.LoadURL(srv.URL + "/stall.csv"); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"url":    f.LoadURL(srv.URL + "/good.csv"),
		"upload": f.Upload("a.csv", strings.NewReader(goodList), -1),
		"remove": f.Remove(),
	} {
		if !errors.Is(err, ErrBusy) {
			t.Errorf("%s: %v", name, err)
		}
	}
	done := make(chan struct{})
	go func() { f.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close does not stop the download")
	}
	noParts(t, f.dir)
	if !errors.Is(f.LoadURL(srv.URL+"/good.csv"), ErrBusy) {
		t.Error("job started after Close")
	}
}

func TestFollow(t *testing.T) {
	var moving atomic.Int32
	f := newFixture(t, Options{Moving: func() { moving.Add(1) }})
	upload := func(list string) {
		t.Helper()
		if err := f.Upload("a.csv", strings.NewReader(list), -1); err != nil {
			t.Fatal(err)
		}
		f.Wait()
	}
	reg := func() string {
		e, _ := f.Lookup("f00001")
		return e.Registration
	}
	first := f.dir
	f.Follow() // nothing there, nothing to do
	upload(goodList)
	f.Follow() // same folder
	if moving.Load() != 0 || f.loaded.Load() != 1 {
		t.Fatalf("followed without a move: %d %d", moving.Load(), f.loaded.Load())
	}

	// a folder that does not exist (drive missing): the list stays until it appears
	second := filepath.Join(t.TempDir(), "drive")
	f.dir = second
	f.Follow()
	if reg() != "ZZ-AAA" || f.State().Job.Err != nil || moving.Load() != 0 {
		t.Fatalf("missing folder: %q %+v", reg(), f.State().Job)
	}
	os.Mkdir(second, 0o700)
	f.Follow()
	if _, err := os.Stat(filepath.Join(second, FileName)); err != nil {
		t.Fatalf("not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(first, FileName)); err != nil {
		t.Fatalf("old file gone: %v", err)
	}
	if reg() != "ZZ-AAA" || moving.Load() != 1 || f.loaded.Load() != 2 {
		t.Fatalf("copy: %q %d %d", reg(), moving.Load(), f.loaded.Load())
	}
	noParts(t, second)

	// a list already there counts and is not overwritten
	upload("hex;registration\nf00001;ZZ-NEW\n")
	f.dir = first
	f.Follow()
	if reg() != "ZZ-AAA" {
		t.Fatalf("existing list not used: %q", reg())
	}

	// a damaged one is reported once, and the old list is no longer used
	third := t.TempDir()
	os.WriteFile(filepath.Join(third, FileName), []byte("not a database"), 0o600)
	f.dir = third
	f.Follow()
	if s := f.State(); s.Loaded || errKey(s.Job.Err) != "err.reflist.damaged" {
		t.Fatalf("damaged: %+v", s)
	}
	n := moving.Load()
	f.Follow()
	if moving.Load() != n {
		t.Fatal("damaged list tried again")
	}

	// without a loaded list, one that appears is opened (drive missing at start)
	f.dir = second
	f.Follow()
	if reg() != "ZZ-NEW" || f.State().Job.Err != nil {
		t.Fatalf("appeared: %q %+v", reg(), f.State())
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection lost") }

func TestJobUploadProblems(t *testing.T) {
	free := uint64(MinFreeBytes - 1)
	f := newFixture(t, Options{maxBytes: 1000, Free: func(string) (uint64, error) { return free, nil }})
	check := func(name, want string, err error) {
		t.Helper()
		if got := errKey(err); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if s := f.State(); s.Job.Running || errKey(s.Job.Err) != want {
			t.Errorf("%s: state %+v", name, s.Job)
		}
		noParts(t, f.dir)
	}
	check("space", "err.reflist.no_space", f.Upload("a.csv", strings.NewReader(goodList), -1))
	free = MinFreeBytes
	check("declared size", "err.reflist.file_too_large", f.Upload("a.csv", strings.NewReader(goodList), 1001))
	check("real size", "err.reflist.file_too_large", f.Upload("a.csv", strings.NewReader(strings.Repeat("x", 1001)), -1))
	check("read error", "err.reflist.upload", f.Upload("a.csv", failingReader{}, -1))
}
