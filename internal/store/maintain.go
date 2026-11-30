package store

import (
	"fmt"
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
)

// MaintResult describes one maintenance run.
type MaintResult struct {
	DeletedPositions int64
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
// kept; 0 = keep everything), condenses the reception values, runs PRAGMA optimize and a WAL checkpoint, and vacuums when more
// than 20 % of the file is free and the last vacuum is at least a month ago. It holds the
// writer's lock, so queued data waits (and is written afterwards) while it runs.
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
	if err := w.compactMetrics(now); err != nil {
		return res, fmt.Errorf("metrics: %v", err)
	}
	if _, err := db.Exec(`PRAGMA optimize`); err != nil {
		return res, fmt.Errorf("optimize: %v", err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return res, fmt.Errorf("checkpoint: %v", err)
	}
	var pages, free int64
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return res, err
	}
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return res, err
	}
	if pages > 0 {
		res.FreePercent = float64(free) * 100 / float64(pages)
	}
	var lastVac int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(ts),0) FROM events WHERE message LIKE ? OR message LIKE ?`,
		vacuumEventOld+"%", `{"k":"`+vacuumEventKey+`"%`).Scan(&lastVac); err != nil {
		return res, err
	}
	if res.FreePercent/100 > vacuumMinFree && now.Sub(time.UnixMilli(lastVac)) >= vacuumEvery {
		if _, err := db.Exec(`VACUUM`); err != nil {
			return res, fmt.Errorf("VACUUM: %v", err)
		}
		res.Vacuumed = true
		if _, err := db.Exec(`INSERT INTO events(ts, level, message) VALUES (?,?,?)`, now.UnixMilli(), "info",
			i18n.PackKey(vacuumEventKey, "percent", fmt.Sprintf("%.0f", res.FreePercent))); err != nil {
			return res, err
		}
	}
	msg := i18n.PackKey("event.maintenance", "n", res.DeletedPositions)
	if res.Vacuumed {
		msg = i18n.PackKey("event.maintenance_vacuum", "n", res.DeletedPositions)
	}
	w.sysEvent(now, "info", msg)
	return res, nil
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
