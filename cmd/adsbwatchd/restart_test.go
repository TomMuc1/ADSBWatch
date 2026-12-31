package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
)

// The tests here run the real service: this test binary with ADSBW_RUN_MAIN set is adsbwatchd, also after it
// has restarted itself.
func TestMain(m *testing.M) {
	if os.Getenv("ADSBW_RUN_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

type daemon struct {
	t    *testing.T
	dir  string
	base string
	cmd  *exec.Cmd
	out  *bytes.Buffer
	args []string
}

// receiver delivers one aircraft near the house, always with the current time.
func receiver(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/aircraft.json") {
			http.NotFound(w, r)
			return
		}
		now := float64(time.Now().UnixMilli()) / 1000
		fmt.Fprintf(w, `{"now":%.1f,"messages":%d,"aircraft":[{"hex":"3c6444","flight":"DLH1","lat":%.5f,"lon":8.0,"alt_baro":3000,"seen":0,"seen_pos":0,"messages":%d}]}`,
			now, int64(now*10)%1e9, 50+float64(time.Now().UnixMilli()%100000)/1e7, int64(now*10)%1e9)
	}))
	t.Cleanup(s.Close)
	return s.URL + "/data/aircraft.json"
}

func startDaemon(t *testing.T, dir string, args ...string) *daemon {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	s := &daemon{t: t, dir: dir, base: fmt.Sprintf("http://127.0.0.1:%d", port), out: &bytes.Buffer{}}
	s.args = append([]string{"serve", "--config_dir", dir, "--log_dir", t.TempDir(), "--run_dir", t.TempDir(), "--port", fmt.Sprint(port)}, args...)
	s.start()
	t.Cleanup(func() {
		if s.cmd != nil {
			s.cmd.Process.Kill()
			s.cmd.Wait()
		}
	})
	return s
}

func (s *daemon) start() {
	s.t.Helper()
	s.cmd = exec.Command(os.Args[0], s.args...)
	s.cmd.Env = append(os.Environ(), "ADSBW_RUN_MAIN=1")
	s.cmd.Stdout, s.cmd.Stderr = s.out, s.out
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.boot(0)
}

type jobAnswer struct {
	Token, Error string
	Boot         int64 `json:"boot_ms"`
	Result       *struct {
		Kinds   []string
		Cleared bool
		Error   string
	}
}

// boot waits for a process started at another time than before.
func (s *daemon) boot(before int64) jobAnswer {
	s.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var j jobAnswer
		if s.get("/api/backup/job", &j) == nil && j.Boot != before {
			return j
		}
	}
	s.t.Fatalf("no answer from a new process\n%s", s.out)
	return jobAnswer{}
}

func (s *daemon) get(path string, v any) error {
	r, err := http.Get(s.base + path)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("%s: %d", path, r.StatusCode)
	}
	return json.NewDecoder(r.Body).Decode(v)
}

func (s *daemon) post(path, contentType string, body []byte) map[string]any {
	s.t.Helper()
	r, err := http.Post(s.base+path, contentType, bytes.NewReader(body))
	if err != nil {
		s.t.Fatalf("%s: %v\n%s", path, err, s.out)
	}
	defer r.Body.Close()
	var a map[string]any
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil || r.StatusCode != 200 {
		s.t.Fatalf("%s: %d %v", path, r.StatusCode, a)
	}
	return a
}

// clear and restore wait until the service has restarted.
func (s *daemon) clear(path string) jobAnswer {
	s.t.Helper()
	return s.boot(int64(s.post(path, "application/json", []byte("{}"))["boot_ms"].(float64)))
}

func (s *daemon) restore(files map[string][]byte) jobAnswer {
	s.t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, data := range files {
		f, _ := z.Create(name)
		f.Write(data)
	}
	z.Close()
	id := s.post("/api/backup/restore", "application/octet-stream", b.Bytes())["id"].(string)
	for {
		var j jobAnswer
		if err := s.get("/api/backup/job?token="+id, &j); err != nil {
			s.t.Fatal(err)
		}
		if j.Token == "done" {
			break
		}
		if j.Token == "failed" {
			s.t.Fatal(j.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s.boot(int64(s.post("/api/backup/restore/apply", "application/json", []byte(`{"id":"`+id+`"}`))["boot_ms"].(float64)))
}

func (s *daemon) backup() map[string][]byte {
	s.t.Helper()
	r, err := http.Get(s.base + "/api/backup")
	if err != nil {
		s.t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		s.t.Fatalf("%v: %s", err, b)
	}
	out := map[string][]byte{}
	for _, f := range z.File {
		rc, _ := f.Open()
		out[f.Name], _ = io.ReadAll(rc)
		rc.Close()
	}
	return out
}

// tracked waits until the aircraft is in the zone; it then waits in memory to be written.
func (s *daemon) tracked() {
	s.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var st struct {
			InZone int `json:"in_zone"`
			DB     struct{ Buffered int }
		}
		if s.get("/api/status", &st) == nil && st.InZone == 1 && st.DB.Buffered > 0 {
			return
		}
	}
	s.t.Fatalf("the aircraft is not tracked\n%s", s.out)
}

// stop ends the service and returns the number of overflights; every one must have its track.
func (s *daemon) stop() (passes int, took time.Duration) {
	s.t.Helper()
	from := time.Now()
	s.cmd.Process.Signal(syscall.SIGTERM)
	if err := s.cmd.Wait(); err != nil {
		s.t.Fatalf("%v\n%s", err, s.out)
	}
	s.cmd = nil
	took = time.Since(from)
	d, err := store.Open(filepath.Join(s.dir, "adsbwatch.db"))
	if err != nil {
		s.t.Fatal(err)
	}
	defer d.Close()
	var tracks int
	if err := d.SQL.QueryRow(`SELECT (SELECT COUNT(*) FROM passes), (SELECT COUNT(DISTINCT pass_id) FROM tracks)`).Scan(&passes, &tracks); err != nil {
		s.t.Fatal(err)
	}
	if tracks != passes {
		s.t.Errorf("%d overflights, %d with a track", passes, tracks)
	}
	return passes, took
}

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"links_version":2,"language":"en","timezone":"","house":{"lat":50,"lon":8},"zone":{"radius_km":50,"height_to_m":12000},"receiver":{"interval_sec":0.2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return startDaemon(t, dir, "--url", receiver(t))
}

// Clearing and restoring restart the service in the same process. What waits in memory is lost only for the
// files that are replaced, and nothing is there twice.
func TestRestoreRestartsService(t *testing.T) {
	s := newDaemon(t)
	pid := s.cmd.Process.Pid
	s.tracked()
	j := s.clear("/api/metricsdb/clear")
	if j.Result == nil || !j.Result.Cleared || strings.Join(j.Result.Kinds, ",") != "metrics" || j.Result.Error != "" {
		t.Errorf("clear: %+v", j.Result)
	}
	if s.cmd.Process.Pid != pid || s.cmd.ProcessState != nil {
		t.Error("another process")
	}
	s.tracked()
	b := s.backup() // the overflight before the restart and the running one
	s.tracked()
	if j = s.restore(map[string][]byte{"config.json": b["config.json"]}); j.Result == nil || strings.Join(j.Result.Kinds, ",") != "settings" {
		t.Errorf("settings: %+v", j.Result)
	}
	s.tracked()
	if n, _ := s.stop(); n != 3 {
		t.Errorf("%d overflights after restoring only the settings, want 3", n)
	}
	s.start()
	s.tracked()
	if j = s.clear("/api/db/clear"); j.Result == nil || strings.Join(j.Result.Kinds, ",") != "overflights" {
		t.Errorf("clear: %+v", j.Result)
	}
	s.tracked()
	if n, _ := s.stop(); n != 1 {
		t.Errorf("%d overflights after clearing, want only the running one", n)
	}
	s.start()
	s.tracked()
	delete(b, "config.json")
	if j = s.restore(b); j.Result == nil || len(j.Result.Kinds) != 3 || j.Result.Error != "" {
		t.Errorf("restore: %+v", j.Result)
	}
	s.tracked()
	if n, _ := s.stop(); n != 3 {
		t.Errorf("%d overflights after restoring two, want them and the running one", n)
	}
}

// A damaged aircraft list gives the red dot and a system event until another one is loaded (SPEC 8).
func TestDamagedListIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, reflist.FileName), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startDaemon(t, dir)
	unusable := func() string {
		t.Helper()
		var w struct{ Unusable []string }
		if err := s.get("/api/warnings", &w); err != nil {
			t.Fatal(err)
		}
		return strings.Join(w.Unusable, ",")
	}
	if got := unusable(); got != reflist.FileName {
		t.Errorf("unusable: %q", got)
	}
	var sys struct {
		Events []struct{ Level, Message string }
	}
	if err := s.get("/api/system", &sys); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range sys.Events {
		if e.Level == "error" && strings.Contains(e.Message, reflist.FileName) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("events: %+v", sys.Events)
	}
	list, err := os.ReadFile("../../testdata/reflist/tar1090.csv")
	if err != nil {
		t.Fatal(err)
	}
	s.post("/api/reflist/upload?name=list.csv", "application/octet-stream", list)
	for end := time.Now().Add(20 * time.Second); unusable() != ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still unusable after a new list")
		}
	}
}

// A second service on the same folder ends at once and leaves the files alone.
func TestSecondServiceRefused(t *testing.T) {
	s := newDaemon(t)
	c := exec.Command(os.Args[0], "serve", "--config_dir", s.dir, "--log_dir", t.TempDir(), "--port", "0")
	c.Env = append(os.Environ(), "ADSBW_RUN_MAIN=1")
	if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "in use by another") {
		t.Errorf("%v: %s", err, out)
	}
}

// A mail that waits for its next attempt when the service ends is in the alert log as given up.
func TestStopLogsWaitingMail(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"links_version":2,"language":"en","timezone":"","house":{"lat":50,"lon":8},"zone":{"radius_km":50,"height_to_m":12000},"receiver":{"interval_sec":0.2},
		"alarm":{"rules":[{"name":"Near","enabled":true,"radius_km":50,"height_to_m":12000}]},
		"mail":{"send":true,"preset":"custom","server":"127.0.0.1","port":1,"security":"none","user":"a@example.com","from":"a@example.com","recipients":["b@example.com"],"max_per_hour":10}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startDaemon(t, dir, "--url", receiver(t))
	s.tracked()
	time.Sleep(500 * time.Millisecond) // the first attempt is refused at once
	s.stop()
	d, err := store.Open(filepath.Join(dir, "adsbwatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var got string
	if err := d.SQL.QueryRow(`SELECT group_concat(status) FROM (SELECT status FROM alarms WHERE pass_id IS NOT NULL ORDER BY id)`).Scan(&got); err != nil || got != "error,gave_up" {
		t.Errorf("%q %v\n%s", got, err, s.out)
	}
}

// Without a house nothing is stored any more: the running overflights end, and a new one begins with the next house.
func TestHouseRemovedEndsOverflights(t *testing.T) {
	s := newDaemon(t)
	house := func(v string) {
		t.Helper()
		r, _ := http.NewRequest("PUT", s.base+"/api/config", strings.NewReader(`{"house":`+v+`}`))
		r.Header.Set("Content-Type", "application/json")
		a, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Body.Close()
		if b, _ := io.ReadAll(a.Body); a.StatusCode != 200 {
			t.Fatalf("%d %s", a.StatusCode, b)
		}
	}
	s.tracked()
	house(`{"lat":null,"lon":null}`)
	time.Sleep(2500 * time.Millisecond)
	house(`{"lat":50,"lon":8}`)
	s.tracked()
	if n, _ := s.stop(); n != 2 {
		t.Errorf("%d overflights, want 2", n)
	}
}

// Our receiver gets the location of restored settings, and only then: one set by hand in its settings file must
// survive every other start (SPEC 8).
func TestRestorePassesLocationOn(t *testing.T) {
	run, err := os.MkdirTemp("/tmp", "own") // the path of a socket must be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(run)
	l, err := net.Listen("unix", filepath.Join(run, "adsbwatch_receiver.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan string, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			if strings.HasPrefix(line, "location ") {
				got <- strings.TrimSpace(line)
			}
			io.WriteString(c, `{"ok":true}`+"\n")
			c.Close()
		}
	}()
	none := func(when string) {
		t.Helper()
		select {
		case line := <-got:
			t.Errorf("%s: %q", when, line)
		case <-time.After(5 * time.Second): // it looks every 2 s
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"links_version":2,"language":"en","timezone":"","house":{"lat":50,"lon":8},"zone":{"radius_km":50,"height_to_m":12000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startDaemon(t, dir, "--url", receiver(t), "--run_dir", run)
	none("start")
	b := s.backup()
	other := regexp.MustCompile(`("lat": *)50\b`).ReplaceAll(b["config.json"], []byte("${1}51"))
	if bytes.Equal(other, b["config.json"]) {
		t.Fatalf("no location in the backup: %s", other)
	}
	delete(b, "config.json")
	s.restore(b)
	none("only databases restored")
	s.restore(map[string][]byte{"config.json": other})
	select {
	case line := <-got:
		if line != "location 51.000000 8.000000" {
			t.Errorf("%q", line)
		}
	case <-time.After(10 * time.Second):
		t.Errorf("the location was not passed on\n%s", s.out)
	}
	s.stop()
	s.start()
	none("start after the restore")
}
