package swap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// The exchange of files at the start of the service (SPEC 8). The new files wait complete next to the ones
// they replace (TmpSuffix; an empty one means "start empty"). An empty marker file, which needs no room on a
// full card, releases them; its name says how far the exchange is, so that a start after an interruption goes
// on there. The files must not be open meanwhile.

// State is how far an exchange is.
type State string

const (
	None    State = ""
	Ready   State = "restore.ready"   // the new files are complete, none or some are in place
	Swapped State = "restore.swapped" // all are in place, the previous ones are kept (OldSuffix)
	Back    State = "restore.back"    // the previous files are being put back
	Done    State = "restore.done"    // the new files work, the previous ones can go
)

// logSuffixes are the logs that belong to a database file by their name.
var logSuffixes = []string{"-wal", "-journal"}

// step runs before every change of the disk; tests interrupt there.
var step = func() {}

// Marker is the folder of the marker file.
type Marker string

// State reads how far the exchange is.
func (m Marker) State() State {
	for _, s := range []State{Ready, Swapped, Back, Done} {
		if exists(filepath.Join(string(m), string(s))) {
			return s
		}
	}
	return None
}

// Release lets the next start put the new files of paths in place.
func (m Marker) Release(paths []string) error {
	if s := m.State(); s != None {
		return fmt.Errorf("%s exists", s)
	}
	for _, p := range paths {
		if err := Remove(p + OldSuffix); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(p)); err != nil {
			return err
		}
	}
	name := filepath.Join(string(m), string(Ready))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = f.Close(); err == nil {
		err = syncDir(string(m))
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

// Set moves the marker on; None ends the exchange.
func (m Marker) Set(to State) error {
	from := m.State()
	if from == to {
		return nil
	}
	step()
	name := filepath.Join(string(m), string(from))
	var err error
	if to == None {
		err = os.Remove(name)
	} else {
		err = os.Rename(name, filepath.Join(string(m), string(to)))
	}
	if err != nil {
		return err
	}
	return syncDir(string(m))
}

// Forward puts the new file of path in place, if there is one, and keeps the previous one with its log. A path
// without a file gets an empty previous one, so that Backward knows. Run again, it goes on.
func Forward(path string) error {
	if !exists(path + TmpSuffix) {
		return nil
	}
	old := path + OldSuffix
	switch {
	case exists(old): // moved before an interruption
	case exists(path):
		for _, s := range logSuffixes {
			if err := move(path+s, old+s); err != nil {
				return err
			}
		}
		step()
		if err := remove(path + "-shm"); err != nil {
			return err
		}
		if err := move(path, old); err != nil {
			return err
		}
	default:
		// Logs without their database would be played into the new file.
		for _, s := range append([]string{"-shm"}, logSuffixes...) {
			step()
			if err := remove(path + s); err != nil {
				return err
			}
		}
		step()
		if err := os.WriteFile(old, nil, 0o600); err != nil {
			return err
		}
	}
	if err := move(path+TmpSuffix, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// Backward undoes Forward, whether it was finished or not. Run again, it goes on.
func Backward(path string) error {
	old := path + OldSuffix
	st, err := os.Stat(old)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil { // path is the new file, or gone already
		if exists(path) {
			step()
			if err := Remove(path); err != nil {
				return err
			}
		}
	}
	for _, s := range logSuffixes {
		if err := move(old+s, path+s); err != nil {
			return err
		}
	}
	if err != nil {
		return nil // never moved, or back already
	}
	step()
	if st.Size() == 0 { // there was no file before
		err = os.Remove(old)
	} else {
		err = os.Rename(old, path)
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// move renames a file; a missing one is no error.
func move(from, to string) error {
	if !exists(from) {
		return nil
	}
	step()
	return os.Rename(from, to)
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// syncDir makes renames in dir last through a power failure; replaceable because it is slow.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
