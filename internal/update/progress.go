package update

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"adsbwatch/internal/i18n"
)

// DefaultRunDir is where the running update tells how far it is. The web service only reads there.
const DefaultRunDir = "/run/adsbwatch_update"

const (
	progressName = "progress.json"
	lockName     = "lock"
	cancelName   = "cancel" // made by the helper, see pi/receiver_helper.sh
)

// The steps of an update.
const (
	StepLoading    = "loading"
	StepVerifying  = "verifying"
	StepInstalling = "installing"
	StepRestarting = "restarting" // the new version is in its place and is being started
)

// The results of an update that has ended.
const (
	ResultDone      = "done"
	ResultCancelled = "cancelled"
	ResultFailed    = "failed" // nothing was changed
	ResultBack      = "back"   // the new version did not start, the one before is back
	ResultSilent    = "silent" // the new version is installed, but has not answered
)

// Progress is what is known about the running or the last update.
type Progress struct {
	Version   string `json:"version"` // the new one
	From      string `json:"from"`
	Step      string `json:"step"`
	StartedMS int64  `json:"started_ms"`
	EndedMS   int64  `json:"ended_ms,omitempty"` // 0 = running
	Done      int64  `json:"done,omitempty"`     // bytes loaded
	Total     int64  `json:"total,omitempty"`
	Result    string `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`  // i18n.Pack
	Output    string `json:"output,omitempty"` // the last lines of the installer, if it has failed
}

// Running reports whether the update still goes on.
func (p Progress) Running() bool { return p.StartedMS != 0 && p.EndedMS == 0 }

// Outcome is the result for a service of version own, which knows better: if it is the new one, the update has worked,
// whatever the installer said.
func (p Progress) Outcome(own string) string {
	if !p.Running() && own == p.Version && own != p.From {
		return ResultDone
	}
	return p.Result
}

// ReadProgress returns the running or the last update since the start of the computer; ok is false without one.
func ReadProgress(runDir string) (p Progress, ok bool) {
	if p, ok = readProgress(runDir); !ok || !p.Running() || !unlocked(runDir) {
		return p, ok
	}
	// It has just ended, or it was killed.
	if p, ok = readProgress(runDir); ok && p.Running() {
		p.EndedMS, p.Result, p.Error = time.Now().UnixMilli(), ResultFailed, i18n.PackKey("err.update.interrupted")
		if p.Step == StepRestarting {
			p.Result = ResultSilent
		}
	}
	return p, ok
}

func readProgress(runDir string) (p Progress, ok bool) {
	b, err := os.ReadFile(filepath.Join(runDir, progressName))
	return p, err == nil && json.Unmarshal(b, &p) == nil && p.StartedMS != 0
}

func (p Progress) write(runDir string) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	name := filepath.Join(runDir, progressName)
	if err := os.WriteFile(name+".new", b, 0o644); err != nil {
		return err
	}
	if err := os.Chmod(name+".new", 0o644); err != nil { // the web service reads it, whatever the umask of root is
		return err
	}
	return os.Rename(name+".new", name)
}

// unlocked reports whether no update holds the lock; false if that is not known.
func unlocked(runDir string) bool {
	f, err := os.Open(filepath.Join(runDir, lockName))
	if err != nil {
		return false
	}
	defer f.Close() // frees the lock again
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil
}
