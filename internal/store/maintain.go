package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/i18n"
)

const (
	// MaintHour/MaintMinute: nightly maintenance time (SPEC 8), local time.
	MaintHour, MaintMinute = 3, 30
	vacuumMinFree          = 0.20                // VACUUM only when more than 20 % of the file is free
	vacuumEvery            = 30 * 24 * time.Hour // ... and at most monthly
	deleteChunk            = 20000               // rows per DELETE so the writer is never blocked for long
	lastVacuumKey          = "last_vacuum"       // meta key: time of the last VACUUM, UTC ms
	vacuumEventKey         = "event.vacuumed"
	metricsVacuumKey       = "event.metrics_vacuumed"
)

// MaintResult describes one maintenance run.
type MaintResult struct {
	FreePercent float64 // free pages before VACUUM, in percent of the file
	Vacuumed    bool
}

// nightOf is the time of the maintenance on the local day of t.
func nightOf(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, MaintHour, MaintMinute, 0, 0, loc)
}

// NextMaint is the first time of the nightly maintenance after t.
func NextMaint(t time.Time, loc *time.Location) time.Time {
	n := nightOf(t, loc)
	if !n.After(t) {
		y, m, d := t.In(loc).Date()
		n = time.Date(y, m, d+1, MaintHour, MaintMinute, 0, 0, loc)
	}
	return n
}

const (
	catchUpAfter = time.Hour      // a missed run is made up for so long after the start ...
	catchUpAge   = 24 * time.Hour // ... if the last one is longer ago than this
)

// MaintDue reports whether the maintenance is to start now: past 03:30 local time if there was no run on this day yet,
// for a service that was already running then. One that was off at night, every night perhaps, makes up for it an hour
// after its start. last is the start of the last run; one in the future (the clock was wrong) or at the zero of Unix
// time says nothing.
func MaintDue(now, last, started time.Time, loc *time.Location) bool {
	if last.After(now) {
		last = time.Unix(0, 0)
	}
	if night := nightOf(now, loc); !now.Before(night) && started.Before(night) && last.Before(clock.DayOf(now, loc)) {
		return true
	}
	return now.Sub(started) >= catchUpAfter && now.Sub(last) > catchUpAge
}

// Maintain condenses the reception values in metrics.db; overflights are deleted by DeleteOver only.
// Then, for each of the two files, it runs ANALYZE and a WAL checkpoint, and vacuums
// when more than 20 % of the file is free and its last vacuum is at least a month ago. It
// holds w.io, so writing waits until it is done, while Add, AddBlocks, AddAlarm and Status go
// on (w.mu is taken only for the system events). Without the overflight database it does
// nothing (ErrNoDB); without metrics.db it does the overflight database and reports that
// metrics.db was missing. With a damaged file (Damaged) nothing is deleted or vacuumed.
func (w *Writer) Maintain(now time.Time) (MaintResult, error) {
	var res MaintResult
	w.io.Lock()
	defer w.io.Unlock()
	if w.db == nil {
		return res, ErrNoDB
	}
	var metErr error
	if w.mdb == nil {
		metErr = fmt.Errorf("%s: %w", MetricsFileName, ErrNoDB)
	} else if w.damaged() {
		// nothing is deleted
	} else if err := deleteMinutes(w.mdb.SQL, now.Add(-figures.KeepMinutes).Unix()); err != nil {
		metErr = fmt.Errorf("%s: %v", MetricsFileName, err)
	}
	var err error
	if res.FreePercent, res.Vacuumed, err = w.tidy(w.db, now, vacuumEventKey); err != nil {
		return res, err
	}
	if w.mdb != nil {
		if _, _, err := w.tidy(w.mdb, now, metricsVacuumKey); err != nil && metErr == nil {
			metErr = fmt.Errorf("%s: %v", MetricsFileName, err)
		}
	}
	w.startPack(w.db) // had no room or failed before
	w.mu.Lock()
	defer w.mu.Unlock()
	msg := i18n.PackKey("event.maintained")
	if res.Vacuumed {
		msg = i18n.PackKey("event.maintained_vacuum")
	}
	w.sysEvent(w.now(), "info", msg) // the run may have taken an hour
	return res, metErr
}

// tidy runs ANALYZE, a checkpoint and, by the rule of Maintain, VACUUM on d. The time
// of the last vacuum is in the meta table of d itself (key lastVacuumKey); a file without it
// counts as never vacuumed. A vacuum queues a system event. Called with w.io held.
func (w *Writer) tidy(d *DB, now time.Time, key string) (freePercent float64, vacuumed bool, err error) {
	db := d.SQL
	if err := d.analyze(); err != nil {
		return 0, false, fmt.Errorf("analyze: %v", err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return 0, false, fmt.Errorf("checkpoint: %v", err)
	}
	var pages, free int64
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return 0, false, err
	}
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return 0, false, err
	}
	if pages > 0 {
		freePercent = float64(free) * 100 / float64(pages)
	}
	if freePercent/100 <= vacuumMinFree || w.damaged() || d.copies.Load() > 0 || d.packing.Load() { // packing goes on freeing room: only once it is done
		return freePercent, false, nil
	}
	if ok, err := vacuumRoom(d); err != nil || !ok {
		return freePercent, false, err
	}
	var lastVac int64
	var v string
	err = db.QueryRow(`SELECT value FROM meta WHERE key = ?`, lastVacuumKey).Scan(&v)
	if err == nil {
		lastVac, _ = strconv.ParseInt(v, 10, 64)
	} else if err != sql.ErrNoRows {
		return freePercent, false, err
	}
	if age := now.Sub(time.UnixMilli(lastVac)); age >= 0 && age < vacuumEvery { // below 0: the clock was wrong
		return freePercent, false, nil
	}
	if done, err := d.vacuum(); err != nil || !done {
		return freePercent, false, err
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, lastVacuumKey, strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
		return freePercent, true, err
	}
	w.mu.Lock()
	w.sysEvent(w.now(), "info", i18n.PackKey(key, "percent", fmt.Sprintf("%.0f", freePercent)))
	w.mu.Unlock()
	return freePercent, true, nil
}

// vacuumRoom reports whether there is room for VACUUM: SQLite first writes a copy of the pages in use to its folder for
// temporary files, which may be on another disk, and then the same to the log next to the database.
func vacuumRoom(d *DB) (bool, error) {
	pages, free, size, err := filePages(d)
	if err != nil {
		return false, err
	}
	need, dir, temp := uint64((pages-free)*size), filepath.Dir(d.Path), tempDir()
	if sameDisk(dir, temp) {
		need *= 2
	} else if fs, err := freeBytes(temp); err != nil || fs < need {
		return false, nil
	}
	fs, err := freeBytes(dir)
	return err == nil && fs >= need, nil
}

// tempDir is the folder that SQLite takes for temporary files: the first of these that it can write to.
var tempDir = func() string {
	for _, dir := range []string{os.Getenv("SQLITE_TMPDIR"), os.Getenv("TMPDIR"), "/var/tmp", "/usr/tmp", "/tmp"} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() && syscall.Access(dir, 3) == nil { // write and enter
			return dir
		}
	}
	return "."
}

// sameDisk reports whether two folders share their free space; if that is unknown, it assumes so.
var sameDisk = func(a, b string) bool {
	var x, y syscall.Stat_t
	return syscall.Stat(a, &x) != nil || syscall.Stat(b, &y) != nil || x.Dev == y.Dev
}
