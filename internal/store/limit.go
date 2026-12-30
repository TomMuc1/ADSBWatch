package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"time"

	"adsbwatch/internal/i18n"
)

// The size limit of the overflight database (SPEC 8), off unless the user sets one or the card runs short of
// space. What counts is the
// pages in use: deleting does not make the file smaller, its free pages are filled again. At night the
// oldest days (UTC, by the start of the overflights, as in pass_dirty) go one by one until the rest fits.

const (
	limitKeep    = 7 * 24 * time.Hour // never deleted, whatever the limit
	limitReserve = 0.01               // the estimate takes a day this much smaller than it seems
	limitDays    = 30                 // days whose tracks the estimate looks at ...
	limitSample  = 100                // ... and overflights of each
	limitGaps    = 100                // bytes per overflight in the indexes that are not in the order of time
	growthDays   = 30                 // the growth is that of the last days ...
	growthMin    = 7                  // ... and unknown with fewer days of data
)

// limitPause is the rest between two days, so that the service can write meanwhile.
var limitPause = 200 * time.Millisecond

// Used returns the bytes of the pages in use.
func (d *DB) Used() (int64, error) {
	pages, free, size, err := filePages(d)
	return (pages - free) * size, err
}

// Used is DB.Used of the open database.
func (w *Writer) Used() (int64, error) {
	w.mu.Lock()
	db := w.db
	w.mu.Unlock()
	if db == nil {
		return 0, ErrNoDB
	}
	return db.Used()
}

// limitEnd is the time (ms) from which on nothing is deleted: the start of a day.
func limitEnd(now time.Time) int64 { return floorDay(now.Add(-limitKeep).UnixMilli()) * dayMS }

// LimitCut estimates the time before which a limit of so many bytes would delete everything (the start
// of a UTC day); zero if the database is not over it. It adds up the days from the oldest on; what a day frees
// comes from the size of some of its tracks, as those of older versions are larger.
func (d *DB) LimitCut(limit int64, now time.Time) (time.Time, error) {
	used, err := d.Used()
	if err != nil || used <= limit {
		return time.Time{}, err
	}
	rows, err := d.SQL.Query(`SELECT first_ts/86400000, COUNT(*) FROM passes WHERE first_ts IS NOT NULL GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var days, counts []int64
	var n int64
	for rows.Next() {
		var day, c int64
		if err := rows.Scan(&day, &c); err != nil {
			return time.Time{}, err
		}
		days, counts, n = append(days, day), append(counts, c), n+c
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, err
	}
	track, err := d.trackSizes(days)
	if err != nil {
		return time.Time{}, err
	}
	var tracks float64
	for i, c := range counts {
		tracks += track[i] * float64(c)
	}
	rest := 0.0 // per overflight, besides its track
	if n > 0 {
		rest = math.Max(0, (float64(used)-tracks)/float64(n))
	}
	end := limitEnd(now)
	goal := float64(limit) - float64(used)/float64(len(days)+1) // until the night another day comes in
	left, deleted := float64(used), 0.0
	for i, c := range counts {
		if days[i]*dayMS >= end {
			break
		}
		deleted += float64(c)
		left -= float64(c) * (track[i] + rest) * (1 - limitReserve)
		if left+gaps(deleted, float64(n)) <= goal {
			end = min64(end, (days[i]+1)*dayMS)
			break
		}
	}
	return time.UnixMilli(end).UTC(), nil
}

// gaps estimates the bytes that do not become free when the oldest deleted of n overflights go. In the indexes that
// are not in the order of time each page only loses some entries; from about half of them on, pages are merged.
func gaps(deleted, n float64) float64 {
	left := 1 - deleted/n
	return limitGaps * n * (math.Min(1, 2*left) - left)
}

// trackSizes returns the mean size of the tracks of an overflight for each of the days, taken from limitDays of
// them, spread evenly.
func (d *DB) trackSizes(days []int64) ([]float64, error) {
	out := make([]float64, len(days))
	step := (len(days) + limitDays - 1) / limitDays
	for i := 0; i < len(days); i += step {
		var size sql.NullFloat64
		if err := d.SQL.QueryRow(`SELECT AVG(n) FROM (SELECT (SELECT SUM(LENGTH(data)) FROM tracks WHERE pass_id = p.id) AS n FROM passes p
			WHERE first_ts >= ? AND first_ts < ? ORDER BY first_ts LIMIT ?)`, days[i]*dayMS, (days[i]+1)*dayMS, limitSample).Scan(&size); err != nil {
			return nil, err
		}
		for k := i; k < i+step && k < len(days); k++ {
			out[k] = size.Float64
		}
	}
	return out, nil
}

// Growth estimates the bytes the database grows by per day, 0 if it is unknown; it holds n
// overflights, the first of them at first (ms).
func (d *DB) Growth(now time.Time, n int, first int64) (int64, error) {
	days := float64(now.UnixMilli()-first) / float64(dayMS)
	if n == 0 || days < growthMin {
		return 0, nil
	}
	used, err := d.Used()
	if err != nil {
		return 0, err
	}
	var recent int64
	if err := d.SQL.QueryRow(`SELECT COUNT(*) FROM passes WHERE first_ts >= ?`, now.UnixMilli()-growthDays*dayMS).Scan(&recent); err != nil {
		return 0, err
	}
	return int64(float64(used) / float64(n) * float64(recent) / math.Min(days, growthDays)), nil
}

// DeleteOver deletes the oldest days while the database is larger than allowed says (bytes, 0 = no limit). If that also
// gives a time, the user has agreed to it: then everything before it goes and nothing else, whatever the size. allowed
// is read again before each day, so that a change applies at once. It holds w.io for one day at a time and ends when
// ctx does; the next run goes on, as only the size decides. It returns the number of overflights
// deleted and the time before which there are none left.
func (w *Writer) DeleteOver(ctx context.Context, now time.Time, allowed func() (limit int64, agreed time.Time)) (n int, before time.Time, err error) {
	var r *run
	begin := func(limit int64, agreed time.Time) {
		if r != nil {
			return
		}
		if w.BeforeDelete != nil {
			w.BeforeDelete()
		}
		var total int64 // unknown without a date: the size decides
		if !agreed.IsZero() {
			if err := w.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM passes WHERE first_ts < ?`, min64(limitEnd(now), agreed.UnixMilli())).Scan(&total); err != nil {
				total = 0
			}
		}
		r = w.deleting.start(0, total)
	}
	defer func() {
		if r != nil {
			w.deleting.end(r)
		}
	}()
	for more := true; more && ctx.Err() == nil; {
		var k int
		var end int64
		if k, end, err = w.deleteOldest(ctx, now, allowed, begin); err != nil {
			break
		}
		if more = k > 0; more {
			n, before = n+k, time.UnixMilli(end).UTC()
			r.done.Store(int64(n))
			select {
			case <-ctx.Done():
			case <-time.After(limitPause):
			}
		}
	}
	if ctx.Err() != nil {
		err = nil // the service ends: the next start goes on
	}
	if n > 0 {
		w.SystemEvent(w.now(), "info", i18n.PackKey("event.limit_deleted", "n", n, "date", before.Format("2006-01-02")))
		w.io.Lock()
		if w.db != nil {
			w.startPrepare(w.db) // takes the days out of pass_dirty
		}
		w.io.Unlock()
	}
	return n, before, err
}

// deleteOldest deletes the oldest day that has overflights to delete, see DeleteOver, after calling begin. It returns their number (0 = nothing to do) and the end of the day (ms).
func (w *Writer) deleteOldest(ctx context.Context, now time.Time, allowed func() (int64, time.Time), begin func(int64, time.Time)) (n int, end int64, err error) {
	w.io.Lock()
	defer w.io.Unlock()
	limit, agreed := allowed()
	if limit <= 0 || w.damaged() {
		return 0, 0, nil
	}
	if w.db == nil {
		return 0, 0, ErrNoDB
	}
	stop := limitEnd(now)
	if !agreed.IsZero() {
		stop = min64(stop, agreed.UnixMilli())
	} else if used, err := w.db.Used(); err != nil || used <= limit {
		return 0, 0, err
	}
	// The overflights still being written stay, however long ago they began.
	open := make([]PassKey, 0, len(w.ids))
	for _, r := range w.ids {
		open = append(open, PassKey{ID: r.id})
	}
	keep := ` AND id NOT IN (` + joinIDs(open) + `)`
	var first int64
	err = w.db.SQL.QueryRow(`SELECT first_ts FROM passes WHERE first_ts < ?`+keep+` ORDER BY first_ts LIMIT 1`, stop).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	begin(limit, agreed)
	day := floorDay(first)
	tx, err := w.db.SQL.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	where := ` WHERE first_ts >= ` + strconv.FormatInt(day*dayMS, 10) + ` AND first_ts < ` + strconv.FormatInt((day+1)*dayMS, 10) + keep
	if _, err := tx.ExecContext(ctx, `DELETE FROM alarms WHERE pass_id IN (SELECT id FROM passes`+where+`)`); err != nil {
		return 0, 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM passes`+where) // the tracks go with them
	if err != nil {
		return 0, 0, err
	}
	// What was packed of the day; the triggers have marked it, so it is packed again if something is left.
	for _, table := range []string{"pass_days", "pass_sums", "pass_lists"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE day = ?`, day); err != nil {
			return 0, 0, err
		}
	}
	k, err := res.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	if err := w.db.checkpoint(); err != nil {
		w.logf("checkpoint: %v", err)
	}
	return int(k), (day + 1) * dayMS, nil
}
