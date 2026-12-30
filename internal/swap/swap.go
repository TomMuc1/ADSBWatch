// Package swap exchanges closed SQLite files with their logs so that no interruption loses any.
package swap

import (
	"errors"
	"io/fs"
	"os"
)

// Suffixes of the files an exchange works with.
const (
	OldSuffix = ".old"         // the file that was replaced
	TmpSuffix = ".restore.tmp" // a file on its way in
)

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
