package store

import (
	"time"

	"os"
	"sort"
	"syscall"

	"adsbwatch/internal/i18n"
)

// Event is one system event (SPEC 8, table events).
type Event struct {
	TS      int64  `json:"ts"`
	Level   string `json:"level"` // info, warn, error
	Message string `json:"message"`
}

// Events returns the newest n system events, newest first: those in the database plus the ones
// still waiting to be written (so a database outage itself is visible while it lasts).
func (w *Writer) Events(n int) ([]Event, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []Event
	for _, e := range w.sys {
		out = append(out, Event{e.ts.UnixMilli(), e.level, e.msg})
	}
	var err error
	if w.db != nil {
		var rows []Event
		rs, qerr := w.db.SQL.Query(`SELECT ts, COALESCE(level,''), COALESCE(message,'') FROM events ORDER BY ts DESC, id DESC LIMIT ?`, n)
		if qerr != nil {
			err = qerr
		} else {
			defer rs.Close()
			for rs.Next() {
				var e Event
				if serr := rs.Scan(&e.TS, &e.Level, &e.Message); serr != nil {
					err = serr
					break
				}
				rows = append(rows, e)
			}
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS > out[j].TS })
	if len(out) > n {
		out = out[:n]
	}
	if out == nil {
		out = []Event{}
	}
	return out, err
}

// DiskInfo is the size of the database files and the free space of their partition.
type DiskInfo struct {
	DBBytes    int64  `json:"db_bytes"`    // database + WAL + shared-memory file
	FreeBytes  uint64 `json:"free_bytes"`  // available to this user on the partition
	TotalBytes uint64 `json:"total_bytes"` // size of the partition
	Error      string `json:"error,omitempty"`
}

// FileSize is the size of the database at path including its WAL and shared-memory file;
// ok is false if the database file itself does not exist. It only looks, it never opens.
func FileSize(path string) (size int64, ok bool) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if st, err := os.Stat(path + suffix); err == nil {
			size += st.Size()
			ok = ok || suffix == ""
		}
	}
	return size, ok
}

// Disk reports file sizes of the database at path and the free space where it lives. Missing
// files count as 0; if the folder is gone (drive unmounted) Error says so.
func Disk(path string) DiskInfo {
	var d DiskInfo
	d.DBBytes, _ = FileSize(path)
	dir := path
	for i := len(dir) - 1; i >= 0; i-- {
		if dir[i] == '/' {
			dir = dir[:i]
			break
		}
	}
	if dir == "" {
		dir = "/"
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		d.Error = i18n.PackKey("err.db.dir_unreachable")
		return d
	}
	d.FreeBytes = uint64(fs.Bavail) * uint64(fs.Bsize)
	d.TotalBytes = uint64(fs.Blocks) * uint64(fs.Bsize)
	return d
}

// SystemEvent records an event of another part of the service (level "info", "warn" or
// "error", packed message). It is written with the next flush.
func (w *Writer) SystemEvent(now time.Time, level, msg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sysEvent(now, level, msg)
}
