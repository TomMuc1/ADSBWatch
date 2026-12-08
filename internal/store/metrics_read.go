package store

import (
	"database/sql"

	"adsbwatch/internal/metrics"
)

// The pages showing the reception values read through the functions of this file.
// Unlike DB they never write, not even what is waiting: that is read from the buffer.

// waiting returns the open metrics.db (nil while unreachable) and the minutes not
// written yet, by their start. The buffer is copied before the database is read,
// so that a write in between cannot make records go missing.
func (w *Writer) waiting() (*DB, map[int64][]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	buf := make(map[int64][]byte, len(w.metrics))
	for _, m := range w.metrics {
		buf[m.ts] = m.data
	}
	return w.mdb, buf
}

// ReadMetrics passes the records of resolution res (60, 300 or 3600 seconds) that
// start between from and to (UTC ms, both included) to fn, in no particular order.
// from should be the start of a period. What is not condensed yet is built from the
// minutes, so the result is the same before and after the nightly run. Without a
// database only the waiting minutes are read and dbOK is false.
func (w *Writer) ReadMetrics(res, from, to int64, fn func(ts int64, v *metrics.Values)) (dbOK bool, err error) {
	db, buf := w.waiting()
	emit := func(ts int64, data []byte) {
		v := metrics.Decode(data)
		fn(ts, &v)
	}
	tail := from // where the minutes take over
	if res != resMinute && db != nil {
		err = queryMetrics(db.SQL, res, from, to, func(ts int64, data []byte) {
			emit(ts, data)
			if end := ts + res*1000; end > tail {
				tail = end
			}
		})
		if err != nil {
			return true, err
		}
	}

	minute := emit
	var parts map[int64]*metrics.Merger
	if res != resMinute {
		parts = map[int64]*metrics.Merger{}
		minute = func(ts int64, data []byte) {
			b := floorMs(ts, res)
			if parts[b] == nil {
				parts[b] = &metrics.Merger{}
			}
			v := metrics.Decode(data)
			parts[b].Add(&v)
		}
	}
	if db != nil {
		err = queryMetrics(db.SQL, resMinute, tail, to, func(ts int64, data []byte) {
			if _, newer := buf[ts]; !newer {
				minute(ts, data)
			}
		})
		if err != nil {
			return true, err
		}
	}
	for ts, data := range buf {
		if ts >= tail && ts <= to {
			minute(ts, data)
		}
	}
	for ts, m := range parts {
		v := m.Values()
		fn(ts, &v)
	}
	return db != nil, nil
}

// OldestMetric returns the start of the oldest record not after to; found is false
// if there is none.
func (w *Writer) OldestMetric(to int64) (ts int64, found bool, err error) {
	db, buf := w.waiting()
	take := func(t int64) {
		if t <= to && (!found || t < ts) {
			ts, found = t, true
		}
	}
	for t := range buf {
		take(t)
	}
	if db != nil {
		// One query per resolution, each answered by the primary key.
		for _, res := range []int64{resMinute, res5Min, resHour} {
			var t sql.NullInt64
			if err := db.SQL.QueryRow(`SELECT MIN(ts) FROM metrics WHERE res = ?`, res).Scan(&t); err != nil {
				return 0, false, err
			}
			if t.Valid {
				take(t.Int64)
			}
		}
	}
	return ts, found, nil
}

func queryMetrics(db *sql.DB, res, from, to int64, fn func(ts int64, data []byte)) error {
	rows, err := db.Query(`SELECT ts, data FROM metrics WHERE res = ? AND ts >= ? AND ts <= ?`, res, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		var data []byte
		if err := rows.Scan(&ts, &data); err != nil {
			return err
		}
		fn(ts, data)
	}
	return rows.Err()
}
