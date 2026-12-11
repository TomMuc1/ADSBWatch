package store

import (
	"fmt"
	"path/filepath"
	"time"

	"adsbwatch/internal/i18n"
)

const (
	// MaintHour/MaintMinute: nightly maintenance time (SPEC 8), local time.
	MaintHour, MaintMinute = 3, 30
	vacuumMinFree          = 0.20                    // VACUUM only when more than 20 % of the file is free
	vacuumEvery            = 30 * 24 * time.Hour     // ... and at most monthly
	deleteChunk            = 20000                   // rows per DELETE so the writer is never blocked for long
	vacuumEventOld         = "Datenbank verkleinert" // events before the language-neutral texts
	vacuumEventKey         = "event.vacuumed"
	metricsVacuumKey       = "event.metrics_vacuumed"
	spaceEventKey          = "event.space_positions"
	// minFreeBytes and minFreeShare: the overflight database keeps this much room (the larger value
	// counts): free space of the file system plus free pages of the file (SPEC 8).
	minFreeBytes = 1 << 30
	minFreeShare = 0.10
)

// MaintResult describes one maintenance run.
type MaintResult struct {
	DeletedPositions int64
	SpaceDeleted     int64   // positions of the oldest overflights deleted to keep free space
	FreePercent      float64 // free pages before VACUUM, in percent of the file
	Vacuumed         bool
}

// MaintDue reports whether the nightly run should start now: the local time is past 03:30 and
// no run has happened on this local day yet. A zero last means "unknown": it counts as run today,
// so restarting the service during the day never triggers an extra run.
func MaintDue(now, last time.Time, loc *time.Location) bool {
	n := now.In(loc)
	if n.Hour() < MaintHour || (n.Hour() == MaintHour && n.Minute() < MaintMinute) {
		return false
	}
	if last.IsZero() {
		return false
	}
	return startOfDay(last, loc).Before(startOfDay(n, loc))
}

// Maintain applies the retention (positions older than retentionMonths are deleted, passes are
// kept; 0 = keep everything) and condenses the reception values in metrics.db. Then, for each
// of the two files, it runs PRAGMA optimize and a WAL checkpoint, and vacuums when more than
// 20 % of the file is free and its last vacuum is at least a month ago. It holds the writer's
// lock, so queued data waits (and is written afterwards) while it runs. Without the overflight
// database it does nothing (ErrNoDB); without metrics.db it does the overflight database and
// reports that metrics.db was missing.
func (w *Writer) Maintain(now time.Time, retentionMonths int) (MaintResult, error) {
	var res MaintResult
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return res, ErrNoDB
	}
	db := w.db.SQL
	if retentionMonths > 0 {
		cutoff := now.AddDate(0, -retentionMonths, 0).UnixMilli()
		for {
			r, err := db.Exec(`DELETE FROM positions WHERE rowid IN (SELECT rowid FROM positions WHERE ts < ? LIMIT ?)`, cutoff, deleteChunk)
			if err != nil {
				return res, fmt.Errorf("retention: %v", err)
			}
			n, _ := r.RowsAffected()
			res.DeletedPositions += n
			if n < deleteChunk {
				break
			}
		}
	}
	var err error
	if res.SpaceDeleted, err = w.freeSpace(now); err != nil {
		return res, err
	}
	var metErr error
	if w.mdb == nil {
		metErr = fmt.Errorf("%s: %w", MetricsFileName, ErrNoDB)
	} else if err := w.compactMetrics(now); err != nil {
		metErr = fmt.Errorf("metrics: %v", err)
	}
	if res.FreePercent, res.Vacuumed, err = w.tidy(w.db, now, vacuumEventKey, vacuumEventOld); err != nil {
		return res, err
	}
	if w.mdb != nil {
		if _, _, err := w.tidy(w.mdb, now, metricsVacuumKey, ""); err != nil && metErr == nil {
			metErr = fmt.Errorf("%s: %v", MetricsFileName, err)
		}
	}
	if res.SpaceDeleted > 0 {
		w.sysEvent(now, "warn", i18n.PackKey(spaceEventKey, "n", res.SpaceDeleted))
	}
	msg := i18n.PackKey("event.maintenance", "n", res.DeletedPositions)
	if res.Vacuumed {
		msg = i18n.PackKey("event.maintenance_vacuum", "n", res.DeletedPositions)
	}
	w.sysEvent(now, "info", msg)
	return res, metErr
}

// tidy runs PRAGMA optimize, a checkpoint and, by the rule of Maintain, VACUUM on d. The last
// vacuum is the newest event with key (or starting with old) in metrics.db or in the queue;
// without metrics.db it is unknown and there is no VACUUM. A vacuum queues such an event.
func (w *Writer) tidy(d *DB, now time.Time, key, old string) (freePercent float64, vacuumed bool, err error) {
	db := d.SQL
	if _, err := db.Exec(`PRAGMA optimize`); err != nil {
		return 0, false, fmt.Errorf("optimize: %v", err)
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
	if w.mdb == nil || freePercent/100 <= vacuumMinFree {
		return freePercent, false, nil
	}
	// VACUUM writes a copy: only with more room than the file is large.
	var pageSize int64
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return freePercent, false, err
	}
	if fs, err := freeBytes(filepath.Dir(d.Path)); err != nil || int64(fs) <= pages*pageSize {
		return freePercent, false, nil
	}
	var lastVac int64
	pattern := `{"k":"` + key + `"%`
	if old == "" {
		old = pattern // no older form
	} else {
		old += "%"
	}
	if err := w.mdb.SQL.QueryRow(`SELECT COALESCE(MAX(ts),0) FROM events WHERE message LIKE ? OR message LIKE ?`,
		old, pattern).Scan(&lastVac); err != nil {
		return freePercent, false, err
	}
	for _, e := range w.sys {
		if i18n.PackedKey(e.msg) == key && e.ts.UnixMilli() > lastVac {
			lastVac = e.ts.UnixMilli()
		}
	}
	if now.Sub(time.UnixMilli(lastVac)) < vacuumEvery {
		return freePercent, false, nil
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		return freePercent, false, fmt.Errorf("VACUUM: %v", err)
	}
	w.sysEvent(now, "info", i18n.PackKey(key, "percent", fmt.Sprintf("%.0f", freePercent)))
	return freePercent, true, nil
}

// MaintInitial is the "last run" to assume at service start: yesterday before 03:30 (tonight's run
// is still due), otherwise today (the next run is tomorrow night).
func MaintInitial(now time.Time, loc *time.Location) time.Time {
	n := now.In(loc)
	if n.Hour() < MaintHour || (n.Hour() == MaintHour && n.Minute() < MaintMinute) {
		return n.AddDate(0, 0, -1)
	}
	return n
}

// freeSpace keeps room for new positions: while the free space (file system plus free pages of
// the database file) is below the target (10 % of the file system, at least 1 GB), it deletes the
// positions of the oldest overflights, in chunks. The overflights themselves stay. It returns the
// number of positions deleted. Called with w.mu held.
func (w *Writer) freeSpace(now time.Time) (int64, error) {
	db := w.db.SQL
	dir := filepath.Dir(w.db.Path)
	fsFree, err := freeBytes(dir)
	if err != nil {
		return 0, nil // unknown: leave everything as it is
	}
	total, err := totalBytes(dir)
	if err != nil {
		return 0, nil
	}
	target := uint64(float64(total) * minFreeShare)
	if target < minFreeBytes {
		target = minFreeBytes
	}
	var pageSize int64
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, err
	}
	short := func() (bool, error) {
		var pages int64
		if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&pages); err != nil {
			return false, err
		}
		return fsFree+uint64(pages*pageSize) < target, nil
	}
	var deleted int64
	var lastTS, lastID int64 = -1 << 62, -1
	for {
		if s, err := short(); err != nil || !s {
			return deleted, err
		}
		var id, ts int64
		err := db.QueryRow(`SELECT id, first_ts FROM passes WHERE (first_ts, id) > (?, ?) ORDER BY first_ts, id LIMIT 1`,
			lastTS, lastID).Scan(&id, &ts)
		if err != nil {
			return deleted, nil // no overflight left (sql.ErrNoRows)
		}
		lastTS, lastID = ts, id
		for {
			r, err := db.Exec(`DELETE FROM positions WHERE rowid IN (SELECT rowid FROM positions WHERE pass_id = ? LIMIT ?)`, id, deleteChunk)
			if err != nil {
				return deleted, fmt.Errorf("free space: %v", err)
			}
			n, _ := r.RowsAffected()
			deleted += n
			if n < deleteChunk {
				break
			}
			if s, err := short(); err != nil || !s {
				return deleted, err
			}
		}
	}
}
