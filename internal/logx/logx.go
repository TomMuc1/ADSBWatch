// Package logx provides the service log file with size-based rotation (SPEC 11)
// and a simple info/debug level.
package logx

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

const (
	// FileName is the active log file inside the log directory.
	FileName = "adsbwatchd.log"
	// MaxSize is the size at which the active file is rotated.
	MaxSize = 5 << 20
	// MaxFiles is the total number of files kept (active + rotated).
	MaxFiles = 5
)

var debug atomic.Bool

// SetLevel sets "info" (default) or "debug".
func SetLevel(level string) error {
	switch level {
	case "", "info":
		debug.Store(false)
	case "debug":
		debug.Store(true)
	default:
		return fmt.Errorf("unknown log level %q (info or debug)", level)
	}
	return nil
}

// Debugf logs only when the level is "debug".
func Debugf(format string, args ...interface{}) {
	if debug.Load() {
		log.Printf("DEBUG "+format, args...)
	}
}

// Rotator is an io.Writer that rotates dir/name at max bytes, keeping files files.
type Rotator struct {
	mu    sync.Mutex
	dir   string
	name  string
	max   int64
	files int
	f     *os.File
	size  int64
}

// NewRotator opens (creating if needed) the log file. Directory 0700, files 0600.
func NewRotator(dir, name string, max int64, files int) (*Rotator, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r := &Rotator{dir: dir, name: name, max: max, files: files}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Rotator) path(i int) string {
	if i == 0 {
		return filepath.Join(r.dir, r.name)
	}
	return filepath.Join(r.dir, fmt.Sprintf("%s.%d", r.name, i))
}

func (r *Rotator) open() error {
	f, err := os.OpenFile(r.path(0), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

func (r *Rotator) rotate() error {
	r.f.Close()
	r.f = nil
	os.Remove(r.path(r.files - 1))
	for i := r.files - 2; i >= 0; i-- {
		os.Rename(r.path(i), r.path(i+1)) // missing files are fine
	}
	return r.open()
}

// Write implements io.Writer. A failing log file never blocks the service.
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return len(p), nil
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			return len(p), nil
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	if err != nil {
		return len(p), nil
	}
	return n, nil
}

// Close closes the active file.
func (r *Rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// Setup directs the standard logger to the rotating file in dir (and to stderr
// when it is a terminal). The returned function closes the file.
func Setup(dir string, level string) (func(), error) {
	if err := SetLevel(level); err != nil {
		return nil, err
	}
	rot, err := NewRotator(dir, FileName, MaxSize, MaxFiles)
	if err != nil {
		return nil, err
	}
	var w io.Writer = rot
	if st, err := os.Stderr.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		w = io.MultiWriter(rot, os.Stderr)
	}
	log.SetOutput(w)
	return func() { rot.Close() }, nil
}
