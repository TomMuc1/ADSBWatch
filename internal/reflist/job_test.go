package reflist

import (
	"context"
	"errors"
	"fmt"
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
	o.Changed = func(_ context.Context, loaded bool) {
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
		if err := f.LoadURLs([]string{srv.URL + path}); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		f.Wait()
		return f.State()
	}
	s := load("/moved")
	if s.Job.Err != nil || s.Job.Running || !s.Loaded || s.Origin.Entries != 2 || s.Origin.Sources[0].Source != srv.URL+"/moved" {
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
		if got := errKey(f.LoadURLs([]string{bad})); got != "err.reflist.url" {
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
	if s := f.State(); !s.Loaded || s.Origin.Sources[0].Source != "my list.csv" || s.Job.Err != nil {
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
	if err := f.Remove(); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("second remove: %v", err)
	}
}

func TestCopyOfDamagedList(t *testing.T) {
	f := newFixture(t, Options{})
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := f.CopyTo(dst); err != ErrNotLoaded {
		t.Errorf("no list: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, FileName), []byte("no list"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.CopyTo(dst); err == nil || err == ErrNotLoaded {
		t.Errorf("damaged list: %v", err)
	}
}

// Deleting a large file takes seconds on a slow card. The live data ask the list all the time and must not wait for it.
func TestLookupWhileFileIsDeleted(t *testing.T) {
	deleting, goOn := make(chan bool), make(chan bool)
	f := newFixture(t, Options{deleting: func() { deleting <- true; <-goOn }})
	if err := f.Upload("a.csv", strings.NewReader(goodList), -1); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	removed, asked := make(chan error), make(chan bool)
	go func() { removed <- f.Remove() }()
	<-deleting
	go func() { f.Lookup("f00001"); f.State(); close(asked) }()
	select {
	case <-asked:
	case <-time.After(2 * time.Second):
		t.Error("the lookup waits until the file is deleted")
	}
	close(goOn)
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	f.Wait()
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
	if err := f.Upload("bad.csv", strings.NewReader("no list"), 7); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if errKey(f.Unusable()) != "err.reflist.damaged" {
		t.Errorf("after a load that failed: %v", f.Unusable())
	}
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if s := f.State(); s.Job.Err != nil || f.Unusable() != nil {
		t.Fatalf("%+v, %v", s, f.Unusable())
	}
}

func TestJobBusyAndClose(t *testing.T) {
	srv := listServer(t)
	f := newFixture(t, Options{})
	if err := f.LoadURLs([]string{srv.URL + "/stall.csv"}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"url":    f.LoadURLs([]string{srv.URL + "/good.csv"}),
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
	if !errors.Is(f.LoadURLs([]string{srv.URL + "/good.csv"}), ErrBusy) {
		t.Error("job started after Close")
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

func TestJobLoadURLs(t *testing.T) {
	srv := listServer(t)
	f := newFixture(t, Options{})
	other := "f00001;WW-OTH;B738;;Other plane\nf00099;WW-NEW;C172\n"
	srv.Config.Handler.(*http.ServeMux).HandleFunc("/other.csv", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, other) })

	if err := f.LoadURLs([]string{srv.URL + "/good.csv", srv.URL + "/other.csv"}); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	s := f.State()
	if s.Job.Err != nil || !s.Loaded || len(s.Origin.Sources) != 2 || s.Origin.Sources[0].Source != srv.URL+"/good.csv" ||
		s.Origin.Sources[1].Source != srv.URL+"/other.csv" {
		t.Fatalf("two lists: %+v", s)
	}
	// first list wins, the second one adds
	if e, _ := f.Lookup("f00001"); e.Registration != "ZZ-AAA" {
		t.Errorf("f00001: %+v", e)
	}
	if e, ok := f.Lookup("f00099"); !ok || e.Registration != "WW-NEW" {
		t.Errorf("f00099: %+v %v", e, ok)
	}
	noParts(t, f.dir)
	if left, _ := filepath.Glob(filepath.Join(f.dir, downloadPartGlob)); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// the second address fails: the old list stays, the message names the address
	bad := srv.URL + "/missing"
	if err := f.LoadURLs([]string{srv.URL + "/good.csv", bad}); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	s = f.State()
	var ie *i18n.Error
	if !errors.As(s.Job.Err, &ie) || ie.Key != "err.reflist.source" || !strings.Contains(s.Job.Err.Error(), bad) {
		t.Errorf("error: %v", s.Job.Err)
	}
	if _, ok := f.Lookup("f00099"); !s.Loaded || !ok || len(s.Origin.Sources) != 2 {
		t.Errorf("old list gone: %+v", s)
	}
	// an unusable second list is named too
	if err := f.LoadURLs([]string{srv.URL + "/good.csv", srv.URL + "/broken.csv"}); err != nil {
		t.Fatal(err)
	}
	f.Wait()
	if s = f.State(); !strings.Contains(fmt.Sprint(s.Job.Err), "/broken.csv") || len(s.Origin.Sources) != 2 {
		t.Errorf("broken: %v", s.Job.Err)
	}
	noParts(t, f.dir)
	if left, _ := filepath.Glob(filepath.Join(f.dir, downloadPartGlob)); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	for _, bad := range [][]string{nil, {}, {"http://example.com/1", "http://example.com/2", "http://example.com/3", "http://example.com/4"},
		{srv.URL + "/good.csv", "ftp://example.com/a"}} {
		if err := f.LoadURLs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
