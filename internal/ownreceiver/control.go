package ownreceiver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"adsbwatch/internal/i18n"
)

const (
	stateFor    = 5 * time.Second // a state is asked for at most this often
	helperLimit = 20 * time.Second
	watchEvery  = 2 * time.Second
	locateAgain = time.Minute // after the helper did not answer
	keepJob     = time.Hour   // a finished job is shown this long
	maxOutput   = 16 << 10
)

// Gains are the steps of the receiver in dB, the last one is the default. The helper
// (pi/receiver_helper.sh) accepts the same ones.
var Gains = []string{"0.0", "0.9", "1.4", "2.7", "3.7", "7.7", "8.7", "12.5", "14.4", "15.7", "16.6", "19.7", "20.7", "22.9", "25.4",
	"28.0", "29.7", "32.8", "33.8", "36.4", "37.2", "38.6", "40.2", "42.1", "43.4", "43.9", "44.5", "48.0", "49.6"}

// State is what the helper says about the receiver of this computer.
type State struct {
	Installed    string `json:"installed"` // version, "" = not installed
	Ready        string `json:"ready"`     // version ready to be installed
	Update       bool   `json:"update"`    // the ready one is newer
	InUse        string `json:"in_use"`    // dump1090-aw, dump1090-fa, readsb or none
	Running      bool   `json:"running"`   // it really runs; without a stick it only tries again and again
	Previous     string `json:"previous"`  // runs again without ours, "" = none
	Gain         string `json:"gain"`
	ExtraOptions string `json:"extra_options"` // of dump1090-fa, not taken over
	Possible     bool   `json:"possible"`      // ours can use a stick here
	Reason       string `json:"reason"`        // why not: too_old, no_package, check
	Text         string `json:"text"`          // what the check says, English
}

// Job is the running or the last work of the helper.
type Job struct {
	Action    string `json:"action"`
	StartedMS int64  `json:"started_ms"`
	Running   bool   `json:"running"`
	Code      *int   `json:"code"` // exit code
}

// OK reports whether a finished job has worked.
func (j Job) OK() bool { return j.Code != nil && *j.Code == 0 }

// Control talks to the helper that may install, switch and set our receiver.
type Control struct {
	// House returns the location of the settings. Finished is called by Run for every job that
	// has ended. Set both before Run.
	House    func() (lat, lon float64, ok bool)
	Finished func(Job)

	socket string
	jobs   string

	mu      sync.Mutex
	state   *State
	stateAt time.Time

	locateMu sync.Mutex
	locate   bool      // the location has to be passed on
	locateAt time.Time // not before
}

// NewControl creates a Control; runDir is /run except in tests.
func NewControl(runDir string) *Control {
	return &Control{socket: filepath.Join(runDir, "adsbwatch_receiver.sock"), jobs: filepath.Join(runDir, "adsbwatch_receiver")}
}

// Available reports whether there is a helper on this computer.
func (c *Control) Available() bool {
	fi, err := os.Stat(c.socket)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// ask sends one line and returns the answer, one line, too. A job goes on with the connection open.
func (c *Control) ask(line string) ([]byte, error) {
	conn, err := net.DialTimeout("unix", c.socket, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(helperLimit))
	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		return nil, err
	}
	b, err := bufio.NewReader(io.LimitReader(conn, 64<<10)).ReadBytes('\n')
	if err == io.EOF {
		if err = nil; len(b) == 0 {
			err = errors.New("no answer")
		}
	}
	return b, err
}

// State returns the state of the receiver, at most stateFor old.
func (c *Control) State() (State, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, job, _ := c.readJobFile() // its start and its end change the state
	if c.state != nil && time.Since(c.stateAt) < stateFor && !job.After(c.stateAt) {
		return *c.state, nil
	}
	b, err := c.ask("status")
	var s State
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		return State{}, err
	}
	c.state, c.stateAt = &s, time.Now()
	return s, nil
}

func (c *Control) forget() {
	c.mu.Lock()
	c.state = nil
	c.mu.Unlock()
}

// ErrBadInput: no such action or gain.
var ErrBadInput = i18n.E("err.web.bad_input")

// Do starts a job: enable, disable, remove, update, or gain with one of Gains.
func (c *Control) Do(action, gain string) error {
	line := ""
	switch action {
	case "enable", "disable", "remove", "update":
		line = action
	case "gain":
		for _, g := range Gains {
			if g == gain {
				line = "gain " + g
			}
		}
	}
	if line == "" {
		return ErrBadInput
	}
	code, err := c.start(line)
	switch {
	case err != nil:
		return i18n.E("err.own.unreachable", "error", err.Error())
	case code == "busy" || code == "no_previous" || code == "no_package" || code == "not_installed":
		return i18n.E("err.own." + code)
	case code != "":
		return ErrBadInput
	}
	return nil
}

// start sends a line that starts a job and returns the code of a refusal.
func (c *Control) start(line string) (string, error) {
	defer c.forget()
	b, err := c.ask(line)
	if err != nil {
		return "", err
	}
	var a struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return "", err
	}
	if !a.OK && a.Error == "" {
		return "", errors.New("bad answer")
	}
	return a.Error, nil
}

// Job returns the running job, or the last one if it ended within the last hour.
func (c *Control) Job() (Job, bool) {
	j, at, ok := c.readJob()
	if ok && !j.Running && time.Since(at) > keepJob {
		return Job{}, false
	}
	return j, ok
}

// readJob reads the state of the last job. The helper holds a lock while it works: without it, a job that is
// noted as running was killed, and has failed.
func (c *Control) readJob() (j Job, changed time.Time, ok bool) {
	if j, changed, ok = c.readJobFile(); ok && j.Running && c.unlocked() {
		if j, changed, ok = c.readJobFile(); ok && j.Running { // not just ended
			j.Running = false
		}
	}
	return j, changed, ok
}

// unlocked reports whether nobody holds the lock of the helper; false if that is not known.
func (c *Control) unlocked() bool {
	f, err := os.Open(filepath.Join(c.jobs, "lock"))
	if err != nil {
		return false
	}
	defer f.Close() // frees the lock again
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil
}

func (c *Control) readJobFile() (j Job, changed time.Time, ok bool) {
	name := filepath.Join(c.jobs, "job.json")
	fi, err := os.Stat(name)
	if err != nil {
		return j, changed, false
	}
	b, err := os.ReadFile(name)
	return j, fi.ModTime(), err == nil && json.Unmarshal(b, &j) == nil
}

// Output returns what the job has printed (English), the end of it if it is long.
func (c *Control) Output() string {
	b, err := os.ReadFile(filepath.Join(c.jobs, "job.log"))
	if err != nil {
		return ""
	}
	if len(b) > maxOutput {
		b = b[len(b)-maxOutput:]
	}
	return string(b)
}

// Locate passes the location of the settings on to our receiver, once no job is running.
func (c *Control) Locate() {
	c.locateMu.Lock()
	c.locate, c.locateAt = true, time.Time{}
	c.locateMu.Unlock()
}

// Run watches the jobs until ctx is cancelled, also one that was started before this service.
func (c *Control) Run(ctx context.Context) {
	last, _, _ := c.readJob()
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			last = c.watch(last)
		}
	}
}

// watch reports a job that has ended since last, and passes on the location.
func (c *Control) watch(last Job) Job {
	j, _, ok := c.readJob()
	if ok && j.Running {
		return j
	}
	if ok && (last.Running || j.StartedMS != last.StartedMS) {
		c.forget()
		if j.OK() && j.Action == "enable" {
			c.Locate()
		}
		c.Finished(j)
	}
	c.passLocation()
	return j
}

func (c *Control) passLocation() {
	c.locateMu.Lock()
	defer c.locateMu.Unlock()
	if !c.locate {
		return
	}
	if lat, lon, ok := c.House(); ok && c.Available() {
		number := func(f float64) string { return strconv.FormatFloat(f, 'f', 6, 64) }
		if time.Now().Before(c.locateAt) {
			return
		}
		if code, err := c.start("location " + number(lat) + " " + number(lon)); err != nil {
			c.locateAt = time.Now().Add(locateAgain)
			return
		} else if code == "busy" {
			return // again with the next look
		}
	}
	c.locate = false
}
