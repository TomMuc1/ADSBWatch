package backup

// backup-state.json in the data folder: what is remembered about backups (SPEC 8). It is not
// part of a backup.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// StateName is the file in the data folder.
const StateName = "backup-state.json"

// State is the content of the file.
type State struct {
	// The reminder to download a backup, times in Unix milliseconds, 0 = never: the last
	// download, the last "Dismiss" and the first start with this reminder.
	LastDownload int64 `json:"last_download,omitempty"`
	Dismissed    int64 `json:"dismissed,omitempty"`
	FirstStart   int64 `json:"first_start,omitempty"`
	// AutoError is why the last automatic backup failed (packed, see i18n.Pack), "" after a
	// successful one.
	AutoError string `json:"auto_error,omitempty"`
}

// RemindAfter is how long after the last of the three times the reminder is due.
const RemindAfter = 30 * 24 * time.Hour

// Due reports whether the reminder is due. Without any time there is nothing to count from.
func (s State) Due(now time.Time) bool {
	last := s.LastDownload
	for _, t := range []int64{s.Dismissed, s.FirstStart} {
		if t > last {
			last = t
		}
	}
	return last > 0 && now.Sub(time.UnixMilli(last)) >= RemindAfter
}

// Started sets the first start if it is not known yet.
func (f *StateFile) Started(now time.Time) error {
	return f.Update(func(s *State) {
		if s.FirstStart == 0 {
			s.FirstStart = now.UnixMilli()
		}
	})
}

// StateFile reads and writes the state.
type StateFile struct {
	Path string
	mu   sync.Mutex
}

// Load returns the state. A missing or damaged file gives the empty state: it holds nothing
// that could not be started again.
func (f *StateFile) Load() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, _ := f.read()
	return s
}

// Update changes the state and saves it.
func (f *StateFile) Update(change func(*State)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.read()
	if err != nil {
		return err
	}
	old := s
	change(&s)
	if s == old {
		return nil // spare the SD card
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.Path), ".state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = tmp.Chmod(autoMode)
	if err == nil {
		_, err = tmp.Write(append(b, '\n'))
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.Path)
}

// read returns an error only if the file is there but cannot be read.
func (f *StateFile) read() (State, error) {
	var s State
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if json.Unmarshal(b, &s) != nil {
		return State{}, nil
	}
	return s, nil
}
