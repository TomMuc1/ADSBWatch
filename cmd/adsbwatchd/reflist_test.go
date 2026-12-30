package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/web"
)

// service is a "serve" command running inside the test.
type service struct {
	t    *testing.T
	base string
	done chan error
	live bool
}

func startService(t *testing.T, dir string) *service {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	s := &service{t: t, base: "http://127.0.0.1:" + port, done: make(chan error, 1), live: true}
	logDir := t.TempDir()
	go func() {
		s.done <- cmdServe([]string{"--replay", "../../testdata/sample.ndjson",
			"--config_dir", dir, "--log_dir", logDir, "--port", port})
	}()
	t.Cleanup(s.stop)
	// The web server answers only after the signal handler is in place, so stop is safe then.
	s.wait("the web server", func() bool {
		select {
		case err := <-s.done:
			s.live = false
			t.Fatalf("service ended: %v", err)
		default:
		}
		return s.get("/api/reflist", &struct{}{}) == nil
	})
	return s
}

// stop ends the service the way Ctrl+C does and waits for the clean shutdown.
func (s *service) stop() {
	if !s.live {
		return
	}
	s.live = false
	self, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = self.Signal(os.Interrupt)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	select {
	case err := <-s.done:
		if err != nil {
			s.t.Errorf("service: %v", err)
		}
	case <-time.After(20 * time.Second):
		s.t.Fatal("service did not stop")
	}
}

func (s *service) wait(what string, ok func() bool) {
	s.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			s.t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func (s *service) get(path string, v interface{}) error {
	c := http.Client{Timeout: 5 * time.Second}
	r, err := c.Get(s.base + path)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return errors.New(r.Status)
	}
	return json.NewDecoder(r.Body).Decode(v)
}

func (s *service) post(path, contentType string, body []byte) {
	s.t.Helper()
	c := http.Client{Timeout: 5 * time.Second}
	r, err := c.Post(s.base+path, contentType, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		b, _ := ioutil.ReadAll(r.Body)
		s.t.Fatalf("%s: %s %s", path, r.Status, b)
	}
}

// listIdle waits until no job runs and says whether a list is loaded.
func (s *service) listIdle() bool {
	s.t.Helper()
	var st struct {
		Loaded bool `json:"loaded"`
		Job    struct {
			Running bool   `json:"running"`
			Error   string `json:"error"`
		} `json:"job"`
	}
	s.wait("the list job", func() bool {
		if err := s.get("/api/reflist", &st); err != nil {
			s.t.Fatal(err)
		}
		return !st.Job.Running
	})
	if st.Job.Error != "" {
		s.t.Fatalf("list job: %s", st.Job.Error)
	}
	return st.Loaded
}

// aircraft waits until the live data has hex and returns it.
func (s *service) aircraft(hex string) (found web.AircraftDTO) {
	s.t.Helper()
	s.wait("aircraft "+hex, func() bool {
		var all []web.AircraftDTO
		if err := s.get("/api/aircraft", &all); err != nil {
			s.t.Fatal(err)
		}
		for _, a := range all {
			if a.Hex == hex {
				found = a
				return true
			}
		}
		return false
	})
	return found
}

// TestServeAircraftList runs the whole service on the replay: a loaded list fills in what
// the receiver lacks, survives a restart and leaves nothing behind when removed (SPEC 3a).
func TestServeAircraftList(t *testing.T) {
	// Keeps an interrupt from ending the test process, whatever the service does.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, os.Interrupt)
	defer signal.Stop(guard)
	defer log.SetOutput(log.Writer()) // the service redirects the log

	dir := t.TempDir()
	cs, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := cs.Get()
	c.Receiver.URL = "http://127.0.0.1:1/data/aircraft.json" // no receiver database
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	list, err := ioutil.ReadFile("../../testdata/reflist/tar1090.csv")
	if err != nil {
		t.Fatal(err)
	}
	list = append(list, "\nabcdef;XX-ZZZ;A320;00;;;;\n"...) // not in the replay

	// What an interrupted import leaves behind; an unfinished archive is not its business.
	parts := []string{reflist.DownloadPartName, reflist.PartName}
	const other = "adsbwatch-20260101-0000.zip.part"
	leave := func() {
		for _, name := range append([]string{other}, parts...) {
			if err := ioutil.WriteFile(filepath.Join(dir, name), []byte("half"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	cleaned := func() {
		t.Helper()
		for _, name := range parts {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s still there after the start (%v)", name, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, other)); err != nil {
			t.Errorf("%s: %v", other, err)
		}
	}
	const hex = "f00001" // in the replay without any receiver data
	check := func(s *service, when, reg, typ string) {
		t.Helper()
		if a := s.aircraft(hex); a.Reg != reg || a.Type != typ {
			t.Errorf("%s: registration %q, type %q; want %q, %q", when, a.Reg, a.Type, reg, typ)
		}
	}

	leave()
	s := startService(t, dir)
	cleaned()
	if s.listIdle() {
		t.Fatal("a list is loaded in an empty folder")
	}
	check(s, "without a list", "", "")

	s.post("/api/reflist/upload?name=tar1090.csv", "application/octet-stream", list)
	if !s.listIdle() {
		t.Fatal("the list is not loaded")
	}
	check(s, "after loading", "XX-AAA", "A20N")
	s.stop()

	leave()
	s = startService(t, dir)
	cleaned()
	if !s.listIdle() {
		t.Fatal("the list is gone after a restart")
	}
	check(s, "after a restart", "XX-AAA", "A20N")

	s.stop()

	// The service died while it brought the known aircraft in line: the next start goes on, also with those that
	// are not received any more.
	rows := func(query string) (n int) {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, acdb.FileName)+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if strings.HasPrefix(query, "SELECT") {
			err = db.QueryRow(query).Scan(&n)
		} else {
			_, err = db.Exec(query)
		}
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	rows(`INSERT INTO aircraft(hex, status) VALUES('abcdef', 'unknown')`)
	const filled = `SELECT count(*) FROM aircraft WHERE hex = 'abcdef' AND registration <> ''`
	s = startService(t, dir)
	s.listIdle()
	if rows(filled) != 0 {
		t.Error("a list that is applied completely is applied again")
	}
	s.stop()
	rows(`DELETE FROM meta WHERE key = 'list'`)
	s = startService(t, dir)
	s.listIdle()
	if rows(filled) != 1 {
		t.Error("the interrupted work was not finished")
	}
	check(s, "after finishing", "XX-AAA", "A20N")
	s.stop()

	// A list that cannot be read any more: nothing is taken away for that, and the page says so.
	file := filepath.Join(dir, reflist.FileName)
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Repeat("damaged ", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	s = startService(t, dir)
	var info struct {
		Loaded bool
		Job    struct{ Error string }
	}
	if err := s.get("/api/reflist", &info); err != nil {
		t.Fatal(err)
	}
	if info.Loaded || rows(filled) != 1 || info.Job.Error == "" {
		t.Errorf("unreadable list: %d aircraft keep its data, error %q", rows(filled), info.Job.Error)
	}
	s.stop()
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	s = startService(t, dir)
	s.listIdle()

	s.post("/api/reflist/remove", "application/json", []byte("{}"))
	if s.listIdle() {
		t.Fatal("the list is still loaded")
	}
	check(s, "after removing", "", "")
	s.stop()

	// What the list had filled in is gone from aircraft.db too.
	s = startService(t, dir)
	check(s, "after removing and a restart", "", "")
}
