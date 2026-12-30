package store

import (
	"syscall"

	"adsbwatch/internal/figures"
)

// freeBytes reports the space available in dir (replaceable in tests).
var freeBytes = FreeBytes

// FreeBytes returns the space available in dir to this user.
func FreeBytes(dir string) (uint64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), nil
}

// Discard drops what waits for the files that the next start replaces (SPEC 8) and lets nothing more be
// written to them.
func (w *Writer) Discard(overflights, metrics bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if overflights {
		w.goneMain = true
		w.takeQueue()
		w.alarms = nil
	}
	if metrics {
		w.goneMetrics = true
		w.sys, w.blocks = nil, map[blockKey]*figures.Block{}
	}
}

// Generation changes when the figures of 1.x were converted: the queries of the figures drop what they kept
// before.
func (w *Writer) Generation() uint64 { return w.figuresGen.Load() }
