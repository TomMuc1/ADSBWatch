package store

import (
	"database/sql"
	"errors"
	"time"

	"os"
	"sort"
	"strings"
	"syscall"

	"adsbwatch/internal/i18n"
)

// Event is one system event (SPEC 8, table events in metrics.db).
type Event struct {
	TS      int64  `json:"ts"`
	Level   string `json:"level"` // info, warn, error
	Message string `json:"message"`
}

// Events returns the newest n system events, newest first: those in the database plus the ones
// still waiting to be written (so a database outage itself is visible while it lasts).
func (w *Writer) Events(n int) ([]Event, error) { return w.newest(n, false) }

// ImportantEvents is Events for warnings and errors only, so that many infos cannot push them
// out of a short list.
func (w *Writer) ImportantEvents(n int) ([]Event, error) { return w.newest(n, true) }

func important(level string) bool { return level == "warn" || level == "error" }

// readEvents calls read with one view of metrics.db (not at all if it is not open) and returns the events that are
// not in that view yet. w.mu is not held while the file is read: a slow card must not hold up the alarms.
func (w *Writer) readEvents(read func(tx *sql.Tx) error) (waiting []sysEvent, err error) {
	w.mu.Lock()
	pending, db := append([]sysEvent(nil), w.pendingSys()...), w.mdb
	w.mu.Unlock()
	if db == nil {
		return pending, nil
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return pending, err
	}
	defer tx.Rollback()
	if err := read(tx); err != nil {
		return pending, err
	}
	for _, e := range pending { // written since they were copied?
		var one int
		err := tx.QueryRow(`SELECT 1 FROM events WHERE ts = ? AND level = ? AND message = ? LIMIT 1`, e.ts.UnixMilli(), e.level, e.msg).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			waiting = append(waiting, e)
		} else if err != nil {
			return pending, err
		}
	}
	return waiting, nil
}

func (w *Writer) newest(n int, onlyImportant bool) ([]Event, error) {
	var out []Event
	waiting, err := w.readEvents(func(tx *sql.Tx) error {
		where := ""
		if onlyImportant {
			where = ` WHERE level IN ('warn','error')`
		}
		rs, err := tx.Query(`SELECT ts, COALESCE(level,''), COALESCE(message,'') FROM events`+where+` ORDER BY ts DESC, id DESC LIMIT ?`, n)
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			var e Event
			if err := rs.Scan(&e.TS, &e.Level, &e.Message); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rs.Err()
	})
	stored := out
	out = nil
	for _, e := range waiting {
		if !onlyImportant || important(e.level) {
			out = append(out, Event{e.ts.UnixMilli(), e.level, e.msg})
		}
	}
	out = append(out, stored...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS > out[j].TS })
	if len(out) > n {
		out = out[:n]
	}
	if out == nil {
		out = []Event{}
	}
	return out, err
}

// EventCount is the number of events of one level and the time of the newest (0 if none).
type EventCount struct {
	N      int   `json:"n"`
	LastTS int64 `json:"last_ts"`
}

// EventCounts are the warnings and errors since a time.
type EventCounts struct {
	Warn  EventCount `json:"warn"`
	Error EventCount `json:"error"`
}

// EventCounts counts warnings and errors at or after since, waiting ones included.
func (w *Writer) EventCounts(since time.Time) (EventCounts, error) {
	var c EventCounts
	add := func(level string, n int, last int64) {
		x := &c.Warn
		if level == "error" {
			x = &c.Error
		}
		x.N += n
		if last > x.LastTS {
			x.LastTS = last
		}
	}
	waiting, err := w.readEvents(func(tx *sql.Tx) error {
		rs, err := tx.Query(`SELECT level, COUNT(*), MAX(ts) FROM events WHERE ts >= ? AND level IN ('warn','error') GROUP BY level`, since.UnixMilli())
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			var level string
			var n int
			var last int64
			if err := rs.Scan(&level, &n, &last); err != nil {
				return err
			}
			add(level, n, last)
		}
		return rs.Err()
	})
	for _, e := range waiting {
		if important(e.level) && !e.ts.Before(since) {
			add(e.level, 1, e.ts.UnixMilli())
		}
	}
	return c, err
}

// KeyEvents returns the system events whose packed message has one of keys: those with a
// time in [from, to), oldest first, and the newest one before from (nil if none; needed for
// a state such as an outage that began earlier). Events still waiting to be written count too.
func (w *Writer) KeyEvents(keys []string, from, to time.Time) (in []Event, before *Event, err error) {
	db, err := w.currentMetrics()
	if err != nil {
		return nil, nil, err
	}
	match := func(msg string) bool {
		k := i18n.PackedKey(msg)
		for _, want := range keys {
			if k != "" && k == want {
				return true
			}
		}
		return false
	}
	// The LIKE is exact for the key (closing quote, escaped wildcards); match checks again.
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	var likes []string
	var args []interface{}
	for _, k := range keys {
		likes = append(likes, `message LIKE ? ESCAPE '\'`)
		args = append(args, `{"k":"`+esc.Replace(k)+`"%`)
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	where := "(" + strings.Join(likes, " OR ") + ")"
	scan := func(q string, a ...interface{}) ([]Event, error) {
		rs, err := db.SQL.Query(q, a...)
		if err != nil {
			return nil, err
		}
		defer rs.Close()
		var out []Event
		for rs.Next() {
			var e Event
			if err := rs.Scan(&e.TS, &e.Level, &e.Message); err != nil {
				return nil, err
			}
			if match(e.Message) {
				out = append(out, e)
			}
		}
		return out, rs.Err()
	}
	sel := `SELECT ts, COALESCE(level,''), COALESCE(message,'') FROM events WHERE ` + where
	in, err = scan(sel+` AND ts >= ? AND ts < ? ORDER BY ts, id`, append(args, from.UnixMilli(), to.UnixMilli())...)
	if err != nil {
		return nil, nil, err
	}
	old, err := scan(sel+` AND ts < ? ORDER BY ts DESC, id DESC LIMIT 1`, append(args, from.UnixMilli())...)
	if err != nil {
		return nil, nil, err
	}
	if len(old) > 0 {
		before = &old[0]
	}
	w.mu.Lock()
	for _, e := range w.pendingSys() {
		if !match(e.msg) {
			continue
		}
		ev := Event{e.ts.UnixMilli(), e.level, e.msg}
		switch {
		case ev.TS >= from.UnixMilli() && ev.TS < to.UnixMilli():
			in = append(in, ev)
		case ev.TS < from.UnixMilli() && (before == nil || ev.TS > before.TS):
			b := ev
			before = &b
		}
	}
	w.mu.Unlock()
	sort.SliceStable(in, func(i, j int) bool { return in[i].TS < in[j].TS })
	return in, before, nil
}

// DiskInfo is the size of the database files and the free space of their partition.
type DiskInfo struct {
	DBBytes    int64  `json:"db_bytes"`    // database + WAL + shared-memory file
	FreeBytes  uint64 `json:"free_bytes"`  // available to this user on the partition
	TotalBytes uint64 `json:"total_bytes"` // size of the partition
	NeedBytes  uint64 `json:"need_bytes"`  // SpaceNeeded for this database and its metrics.db
	// ReplaceBytes is SpaceReplace for them.
	ReplaceBytes uint64 `json:"replace_bytes"`
	Error        string `json:"error,omitempty"`
}

// SpaceNeeded is the free space below which there is a warning (SPEC 8), SpaceReplace the one below which new
// overflights replace the oldest: a backup and a restore need about twice the databases and 1 GB.
func SpaceNeeded(dbBytes uint64) uint64  { return 2*dbBytes + 5<<30 }
func SpaceReplace(dbBytes uint64) uint64 { return 2*dbBytes + 3<<30 }

// spaceBack is how much more must be free for the state below one of the two to end.
const spaceBack = 1 << 29

// Low reports whether there is less free space than needed; was is the state so far, so that the
// warning does not come and go around the threshold.
func (d DiskInfo) Low(was bool) bool { return d.below(d.NeedBytes, was) }

// Replacing reports whether new overflights have to replace the oldest, like Low.
func (d DiskInfo) Replacing(was bool) bool { return d.below(d.ReplaceBytes, was) }

func (d DiskInfo) below(need uint64, was bool) bool {
	if was {
		need += spaceBack
	}
	return d.Error == "" && d.FreeBytes < need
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
	metrics, _ := FileSize(MetricsPath(path))
	size := uint64(d.DBBytes + metrics)
	d.NeedBytes, d.ReplaceBytes = SpaceNeeded(size), SpaceReplace(size)
	return d
}

// SystemEvent records an event of another part of the service (level "info", "warn" or
// "error", packed message). It is written with the next flush.
func (w *Writer) SystemEvent(now time.Time, level, msg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sysEvent(now, level, msg)
}

// currentMetrics returns the open metrics.db; it never opens one. Its readers add the events that
// still wait to be written.
func (w *Writer) currentMetrics() (*DB, error) {
	w.flushSoon()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mdb == nil {
		return nil, ErrNoDB
	}
	return w.mdb, nil
}
