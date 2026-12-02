// Package swap puts one closed SQLite file in the place of another and can undo it.
package swap

import (
	"errors"
	"io/fs"
	"os"
)

// Suffixes of the files a swap leaves behind. A start removes what an interrupted one left.
const (
	OldSuffix = ".old"         // the file that was replaced
	TmpSuffix = ".restore.tmp" // a file on its way in
)

// Swap remembers what In did.
type Swap struct {
	// Old is where the replaced file is now, "" if there was none.
	Old       string
	path, src string
}

// Remove deletes a database file with its log files, if there are any.
func Remove(path string) error {
	var first error
	for _, p := range []string{path + "-wal", path + "-shm", path + "-journal", path} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = err
		}
	}
	return first
}

// In moves the file at path to path+".old" and src to path; src == "" leaves path empty (the
// next open creates it). src may be path+".old" itself, which takes an earlier swap back.
// The database at path must be closed with an empty log. On an error nothing is changed.
func In(path, src string) (Swap, error) {
	s := Swap{path: path, src: src}
	old := path + OldSuffix
	if src == old {
		s.src = path + TmpSuffix
		if err := os.Rename(src, s.src); err != nil {
			return s, err
		}
	}
	back := func() {
		if s.src != src {
			os.Rename(s.src, src)
		}
	}
	if err := Remove(old); err != nil { // left over from an earlier swap
		back()
		return s, err
	}
	switch err := os.Rename(path, old); {
	case err == nil:
		s.Old = old
	case !errors.Is(err, fs.ErrNotExist):
		back()
		return s, err
	}
	os.Remove(path + "-wal") // must not be applied to the new file
	os.Remove(path + "-shm")
	if s.src != "" {
		if err := os.Rename(s.src, path); err != nil {
			if s.Old != "" {
				os.Rename(s.Old, path)
			}
			back()
			return s, err
		}
	}
	return s, nil
}

// Undo reverses In after the new file turned out to be unusable. It must be closed.
func (s Swap) Undo() error {
	os.Remove(s.path + "-wal") // of the new file, must not be applied to the old one
	os.Remove(s.path + "-shm")
	if s.src != "" {
		if err := os.Rename(s.path, s.src); err != nil {
			return err
		}
	} else if err := Remove(s.path); err != nil {
		return err
	}
	if s.Old == "" {
		return nil
	}
	return os.Rename(s.Old, s.path)
}
