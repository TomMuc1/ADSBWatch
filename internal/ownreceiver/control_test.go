package ownreceiver

import (
	"bufio"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

func keyOf(err error) string {
	var e *i18n.Error
	if errors.As(err, &e) {
		return e.Key
	}
	return ""
}

// helper is a made-up helper: it answers with reply and remembers the lines.
type helper struct {
	mu    sync.Mutex
	reply string
	lines []string
	dir   string
}

func newHelper(t *testing.T) (*helper, *Control) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "own") // the path of a socket must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &helper{reply: `{"ok":true}`, dir: dir}
	c := NewControl(dir)
	if c.Available() {
		t.Error("available without a socket")
	}
	l, err := net.Listen("unix", c.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	os.Mkdir(c.jobs, 0o755)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			h.mu.Lock()
			h.lines = append(h.lines, strings.TrimSuffix(line, "\n"))
			conn.Write([]byte(h.reply + "\n"))
			h.mu.Unlock()
			conn.Close()
		}
	}()
	return h, c
}

func (h *helper) set(reply string) { h.mu.Lock(); h.reply = reply; h.mu.Unlock() }

func (h *helper) asked() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := strings.Join(h.lines, "|")
	h.lines = nil
	return s
}

func (h *helper) job(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "adsbwatch_receiver", "job.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestControl(t *testing.T) {
	h, c := newHelper(t)
	if !c.Available() {
		t.Fatal("not available")
	}
	h.set(`{"installed":"1.1.0","ready":"1.1.1","update":true,"in_use":"dump1090-aw","previous":"readsb","gain":"49.6","possible":true}`)
	for i := 0; i < 2; i++ {
		if s, err := c.State(); err != nil || !s.Update || s.Previous != "readsb" || s.Gain != "49.6" {
			t.Fatalf("%+v %v", s, err)
		}
	}
	if got := h.asked(); got != "status" {
		t.Errorf("asked %q, want one status", got)
	}
	h.job(t, `{"action":"enable","started_ms":1,"running":false,"code":0}`)
	if c.State(); h.asked() != "status" {
		t.Error("the state from before the end of a job")
	}
	h.set(`{"ok":true}`)
	for _, x := range [][3]string{{"enable", "", "enable"}, {"gain", "38.6", "gain 38.6"}, {"gain", "50", ""}, {"gain", "38.6;id", ""}, {"location", "", ""}, {"status", "", ""}, {"", "", ""}} {
		err := c.Do(x[0], x[1])
		if got := h.asked(); got != x[2] || (err == nil) != (x[2] != "") {
			t.Errorf("%s %s: sent %q, %v", x[0], x[1], got, err)
		}
	}
	for reply, want := range map[string]string{`{"error":"busy"}`: "err.own.busy", `{"error":"no_previous"}`: "err.own.no_previous",
		`{"error":"unknown"}`: "err.web.bad_input", `{}`: "err.own.unreachable", `x`: "err.own.unreachable"} {
		h.set(reply)
		if err := c.Do("disable", ""); keyOf(err) != want {
			t.Errorf("%s: %v, want %s", reply, err, want)
		}
	}
}

func TestControlJobs(t *testing.T) {
	h, c := newHelper(t)
	var done []string
	c.Finished = func(j Job) {
		word := " failed"
		if j.OK() {
			word = " ok"
		}
		done = append(done, j.Action+word)
	}
	lat, set := 50.25, false
	targets, entered := "", false
	c.Targets = func() (string, bool) { return targets, entered }
	c.House = func() (float64, float64, bool) { return lat, -8.5, set }
	expect := func(what, jobs, lines string) {
		t.Helper()
		if got := strings.Join(done, "|"); got != jobs {
			t.Errorf("%s: finished %q, want %q", what, got, jobs)
		}
		if got := h.asked(); got != lines {
			t.Errorf("%s: asked %q, want %q", what, got, lines)
		}
		done = nil
	}
	last := c.watch(Job{})
	expect("no job yet", "", "")
	h.job(t, `{"action":"enable","started_ms":1,"running":true,"code":null}`)
	last = c.watch(last)
	expect("running", "", "")
	c.Locate()
	last = c.watch(last)
	expect("the location waits for the end", "", "")
	set = true
	h.job(t, `{"action":"enable","started_ms":1,"running":false,"code":0}`)
	h.set(`{"error":"busy"}`)
	last = c.watch(last)
	expect("switched on", "enable ok", "location 50.250000 -8.500000")
	h.set(`{"ok":true,"unchanged":true}`)
	last = c.watch(last)
	expect("again after busy", "", "location 50.250000 -8.500000")
	last = c.watch(last)
	expect("only once", "", "")
	h.job(t, `{"action":"disable","started_ms":2,"running":false,"code":1}`)
	last = c.watch(last)
	expect("short job, failed", "disable failed", "")
	set = false
	c.Locate()
	last = c.watch(last)
	expect("no location to pass on", "", "")
	set = true
	c.watch(last)
	expect("nor later", "", "")
	c.Push()
	last = c.watch(last)
	expect("nobody has entered a target", "", "")
	entered, targets = true, "a,1,beast_out [::1],2,beast_reduce_out"
	c.Push()
	h.set(`{"error":"busy"}`)
	last = c.watch(last)
	expect("targets", "", "push "+targets)
	targets = ""
	h.set(`{"ok":true}`)
	last = c.watch(last)
	expect("the newest ones after busy", "", "push")
	h.job(t, `{"action":"update","started_ms":3,"running":false,"code":0}`)
	last = c.watch(last)
	expect("after an update", "update ok", "push")
	h.job(t, `{"action":"enable","started_ms":4,"running":false,"code":0}`)
	last = c.watch(last)
	expect("both after switching on", "enable ok", "location 50.250000 -8.500000|push")
	h.job(t, `{"action":"push","started_ms":5,"running":false,"code":0}`)
	c.watch(last)
	expect("its own job", "push ok", "")

	if j, ok := c.Job(); !ok || j.Action != "push" {
		t.Errorf("last job: %+v %v", j, ok)
	}
	old := time.Now().Add(-2 * keepJob)
	os.Chtimes(filepath.Join(c.jobs, "job.json"), old, old)
	if _, ok := c.Job(); ok {
		t.Error("an old job is still shown")
	}
	os.WriteFile(filepath.Join(c.jobs, "job.log"), []byte(strings.Repeat("x", maxOutput)+"end"), 0o644)
	if o := c.Output(); len(o) != maxOutput || !strings.HasSuffix(o, "end") {
		t.Errorf("output of %d bytes", len(o))
	}
}

// The helper accepts exactly the steps that the page offers.
func TestGainsOfHelper(t *testing.T) {
	b, err := os.ReadFile("../../pi/receiver_helper.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^GAINS="(.*)"$`).FindSubmatch(b)
	if m == nil || strings.Join(strings.Fields(string(m[1])), " ") != strings.Join(Gains, " ") {
		t.Errorf("helper: %s", m)
	}
}

// A job of the helper keeps the connection open while it works; the answer is there before.
func TestControlAnswerBeforeTheEnd(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "own")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	c := NewControl(dir)
	l, err := net.Listen("unix", c.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan bool)
	defer close(done)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.Write([]byte(`{"ok":true}` + "\n"))
		<-done
	}()
	from := time.Now()
	if err := c.Do("enable", ""); err != nil {
		t.Error(err)
	}
	if d := time.Since(from); d > time.Second {
		t.Errorf("waited %v for the end of the job", d)
	}
}

// A helper that was killed leaves its job noted as running, but not its lock.
func TestControlKilledJob(t *testing.T) {
	h, c := newHelper(t)
	c.Targets = func() (string, bool) { return "", false }
	var done []Job
	c.Finished = func(j Job) { done = append(done, j) }
	c.House = func() (float64, float64, bool) { return 0, 0, false }
	h.job(t, `{"action":"disable","started_ms":5,"running":true,"code":null}`)
	if j, ok := c.Job(); !ok || !j.Running {
		t.Errorf("without a lock file it is not known: %+v", j)
	}
	lock, err := os.Create(filepath.Join(c.jobs, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	last := c.watch(Job{})
	if j, ok := c.Job(); !ok || !j.Running || len(done) != 0 {
		t.Errorf("at work: %+v, %v", j, done)
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if j, ok := c.Job(); !ok || j.Running || j.OK() {
		t.Errorf("killed: %+v", j)
	}
	last = c.watch(last)
	c.watch(last)
	if len(done) != 1 || done[0].OK() || done[0].Action != "disable" {
		t.Errorf("reported %+v", done)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Error("the lock is not free for the next job")
	}
}

// The location is not lost when the helper does not answer.
func TestLocationAgain(t *testing.T) {
	h, c := newHelper(t)
	c.House = func() (float64, float64, bool) { return 50, 8, true }
	c.Finished = func(Job) {}
	c.Targets = func() (string, bool) { return "", false }
	const line = "location 50.000000 8.000000"
	h.set("x")
	c.Locate()
	c.watch(Job{})
	c.watch(Job{})
	if got := h.asked(); got != line {
		t.Errorf("asked %q, want once until the pause is over", got)
	}
	h.set(`{"ok":true}`)
	c.location.at = time.Now()
	c.watch(Job{})
	c.watch(Job{})
	if got := h.asked(); got != line {
		t.Errorf("after the pause: %q", got)
	}
}

// Our receiver gets the targets again if it has others than the settings, but not all the time.
func TestControlLooksAtTargets(t *testing.T) {
	h, c := newHelper(t)
	c.House = func() (float64, float64, bool) { return 0, 0, false }
	c.Finished = func(Job) {}
	line, entered := "a,1,beast_out", true
	c.Targets = func() (string, bool) { return line, entered }
	state := func(version, connectors string) {
		h.set(`{"ok":true,"installed":"` + version + `","connectors":"` + connectors + `"}`)
	}
	look := func(what, want string) {
		t.Helper()
		c.forget()
		c.watch(Job{})
		if got := h.asked(); got != want {
			t.Errorf("%s: asked %q, want %q", what, got, want)
		}
	}
	later := func() { c.looked = c.looked.Add(-lookEvery) }
	state("1.2.0", "")
	c.Push()
	look("passed on", "push "+line)
	look("no look right after it", "")
	later()
	look("the receiver has none", "status|push "+line)
	later()
	state("1.2.0", line)
	look("it has them", "status")
	look("no look again", "")
	later()
	state("1.1.7", "")
	look("too old", "status")
	later()
	state("", "")
	look("not installed", "status")
	later()
	entered = false
	look("nobody has entered a target", "")
}
