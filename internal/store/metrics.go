package store

import (
	"context"
	"database/sql"
	"os"
	"time"

	"adsbwatch/internal/metrics"
)

const (
	// resMinute is the resolution of the records as they are collected, in seconds.
	resMinute = 60
	// maxMetrics bounds the records waiting while the database is unreachable: 48 hours.
	// It is separate from MaxBuffered, so they never displace positions.
	maxMetrics = 48 * 60

	// The coarser resolutions the nightly run builds from the minutes, in seconds.
	res5Min = 5 * 60
	resHour = 60 * 60

	keepMinutes = 48 * time.Hour
	keep5Min    = 30 * 24 * time.Hour // hours are kept forever
	// A minute is handed over shortly after it ended; until then it may still be missing.
	compactGrace = 2 * time.Minute
)

type metricRow struct {
	ts   int64 // start of the minute, UTC ms
	data []byte
}

// AddMetrics queues one minute of reception values for the next write; nil is ignored.
// Unlike passes they are no reason to write before a page reads the database.
func (w *Writer) AddMetrics(r *metrics.Record) {
	if r == nil {
		return
	}
	row := metricRow{r.TS.UnixMilli(), r.Values.Encode()}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.metrics = append(w.metrics, row)
	if n := len(w.metrics) - maxMetrics; n > 0 {
		w.metrics = w.metrics[n:]
	}
}

// writeMetricsTx stores the waiting records. A minute written before (restart within
// the minute, clock set back) is replaced.
func (w *Writer) writeMetricsTx(tx *sql.Tx) error {
	if len(w.metrics) == 0 {
		return nil
	}
	ins, err := tx.Prepare(`INSERT OR REPLACE INTO metrics(res, ts, data) VALUES (?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for _, m := range w.metrics {
		if _, err := ins.Exec(resMinute, m.ts, m.data); err != nil {
			return err
		}
	}
	return nil
}

// compactMetrics builds the 5 minute and hourly records from the minutes, then
// deletes minutes older than 48 hours and 5 minute records older than 30 days.
// It only builds periods that are over and have none yet, so nights without a run
// are caught up and a second run changes nothing. The caller holds w.mu.
func (w *Writer) compactMetrics(now time.Time) error {
	// A period with records still waiting to be written is not complete yet.
	end := now.Add(-compactGrace).UnixMilli()
	for _, m := range w.metrics {
		if m.ts < end {
			end = m.ts
		}
	}
	for _, res := range []int64{res5Min, resHour} {
		if err := compactTo(w.db.SQL, res, end); err != nil {
			return err
		}
	}
	// Only whole hours before end are certain to be part of both resolutions.
	del := now.Add(-keepMinutes).UnixMilli()
	if end < del {
		del = end
	}
	if err := deleteMetrics(w.db.SQL, resMinute, floorMs(del, resHour)); err != nil {
		return err
	}
	return deleteMetrics(w.db.SQL, res5Min, now.Add(-keep5Min).UnixMilli())
}

// floorMs returns the start of the period of res seconds containing ts (UTC ms).
func floorMs(ts, res int64) int64 { return ts - ts%(res*1000) }

// compactTo adds the missing records of resolution res for all periods ending by end.
func compactTo(db *sql.DB, res, end int64) error {
	limit := floorMs(end, res) // the first period that is not over
	have := map[int64]bool{}
	rows, err := db.Query(`SELECT ts FROM metrics WHERE res = ?1 AND ts >=
		(SELECT MIN(ts) FROM metrics WHERE res = ?2) - ?1 * 1000`, res, resMinute)
	if err != nil {
		return err
	}
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			rows.Close()
			return err
		}
		have[ts] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = db.Query(`SELECT ts, data FROM metrics WHERE res = ? AND ts < ? ORDER BY ts`, resMinute, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out []metricRow
	var m metrics.Merger
	cur := int64(-1)
	finish := func() {
		if cur >= 0 && !have[cur] {
			v := m.Values()
			out = append(out, metricRow{cur, v.Encode()})
		}
	}
	for rows.Next() {
		var ts int64
		var data []byte
		if err := rows.Scan(&ts, &data); err != nil {
			return err
		}
		if b := floorMs(ts, res); b != cur {
			finish()
			cur, m = b, metrics.Merger{}
		}
		v := metrics.Decode(data)
		m.Add(&v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	if err := rows.Close(); err != nil {
		return err
	}
	if len(out) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range out {
		if _, err := tx.Exec(`INSERT INTO metrics(res, ts, data) VALUES (?,?,?)`, res, r.ts, r.data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteMetrics removes the records of resolution res older than before, in chunks.
func deleteMetrics(db *sql.DB, res, before int64) error {
	for {
		r, err := db.Exec(`DELETE FROM metrics WHERE res = ?1 AND ts IN
			(SELECT ts FROM metrics WHERE res = ?1 AND ts < ?2 ORDER BY ts LIMIT ?3)`, res, before, deleteChunk)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n < deleteChunk {
			return err
		}
	}
}

// copyMetrics takes the history of the reception values over from the database file
// at src into db, which would otherwise start without it after archiving.
func copyMetrics(db *DB, src string) (err error) {
	ctx := context.Background()
	// ATTACH belongs to one connection.
	c, err := db.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `ATTACH DATABASE ? AS old`, src); err != nil {
		return err
	}
	defer func() {
		if _, e := c.ExecContext(ctx, `DETACH DATABASE old`); err == nil {
			err = e
		}
		// Reading may leave helper files next to src; an empty log holds no data.
		if st, e := os.Stat(src + "-wal"); e != nil || st.Size() == 0 {
			os.Remove(src + "-wal")
			os.Remove(src + "-shm")
		}
	}()
	_, err = c.ExecContext(ctx, `INSERT OR REPLACE INTO main.metrics(res, ts, data) SELECT res, ts, data FROM old.metrics`)
	return err
}
