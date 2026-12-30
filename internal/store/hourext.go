package store

import (
	"database/sql"
	"encoding/binary"
	"math"
	"time"

	"adsbwatch/internal/figures"
)

// The curves of 30 days have steps of an hour but show the smallest and largest value of a minute.
// Reading the 44 000 minute rows for that takes a Raspberry Pi 2 a quarter of a minute, so the
// background job of the days (days.go) keeps the extremes of every hour that has ended in q1_ext.
// Every write of a row of q1 or q60 removes the row of its hour in the same transaction; an hour
// without one is read minute by minute.

// HourExtremes are the extremes per curve over the minutes of an hour, in the order of DayRow.Ext.
type HourExtremes [NumCurves]Extreme

// FormHour returns the extremes of the minute rows of an hour (query.FormHour).
type FormHour func(minutes []*figures.Block) HourExtremes

const (
	hoursPerStep = 24              // hours formed in one transaction
	hourWait     = 5 * time.Minute // after its end, when its last minute is written
)

func encodeExtremes(e *HourExtremes) []byte {
	var b []byte
	for _, x := range e {
		b = binary.AppendUvarint(b, uint64(x.N))
		if x.N > 0 {
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(x.Min))
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(x.Max))
		}
	}
	return b
}

func decodeExtremes(b []byte) (e HourExtremes, ok bool) {
	for i := range e {
		n, k := binary.Uvarint(b)
		if k <= 0 || n > 0 && len(b) < k+16 {
			return e, false
		}
		if b = b[k:]; n > 0 {
			e[i] = Extreme{math.Float64frombits(binary.LittleEndian.Uint64(b)), math.Float64frombits(binary.LittleEndian.Uint64(b[8:])), int64(n)}
			b = b[16:]
		}
	}
	return e, len(b) == 0
}

// dropHourExt removes the extremes of the hours in which rows were written.
func dropHourExt(tx *sql.Tx, hours map[int64]bool) error {
	for h := range hours {
		if _, err := tx.Exec(`DELETE FROM q1_ext WHERE ts = ?`, h); err != nil {
			return err
		}
	}
	return nil
}

// HourStep forms the extremes of the newest hours that have none; now is in UTC seconds. more says
// whether another step may follow.
func (d *DB) HourStep(now int64, form FormHour) (more bool, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	first := figures.Start(now-int64(figures.KeepMinutes/time.Second), figures.Hour) + figures.Hour
	rows, err := tx.Query(`SELECT h.ts FROM q60 h WHERE h.ts >= ?1 AND h.ts <= ?2 AND h.old = 0 AND h.span_s = 3600
		AND h.ts NOT IN (SELECT ts FROM q1_ext)
		AND EXISTS (SELECT 1 FROM q1 m WHERE m.ts >= h.ts AND m.ts < h.ts + 3600 AND m.old = 0) ORDER BY h.ts DESC LIMIT ?3`,
		first, now-figures.Hour-int64(hourWait/time.Second), hoursPerStep)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var hours []int64
	for rows.Next() {
		var h int64
		if err := rows.Scan(&h); err != nil {
			return false, err
		}
		hours = append(hours, h)
	}
	if err := rows.Err(); err != nil || len(hours) == 0 {
		return false, err
	}
	rows.Close()
	for _, h := range hours {
		ms, err := readBlocks(tx, h, h+figures.Hour, figures.Minute, NeedHist|NeedVals)
		if err != nil {
			return false, err
		}
		e := form(ms)
		if _, err := tx.Exec(`INSERT INTO q1_ext(ts, data) VALUES (?, ?)`, h, encodeExtremes(&e)); err != nil {
			return false, err
		}
	}
	return len(hours) == hoursPerStep, tx.Commit()
}

// ReadHourExtremes returns the extremes kept for the hours that start in [from, to), by start.
func (d *DB) ReadHourExtremes(from, to int64) (map[int64]HourExtremes, error) {
	rows, err := d.SQL.Query(`SELECT ts, data FROM q1_ext WHERE ts >= ? AND ts < ?`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]HourExtremes{}
	for rows.Next() {
		var ts int64
		var data sql.RawBytes
		if err := rows.Scan(&ts, &data); err != nil {
			return nil, err
		}
		if e, ok := decodeExtremes(data); ok { // damaged: read from the minutes
			out[ts] = e
		}
	}
	return out, rows.Err()
}

// ReadHourExtremes is DB.ReadHourExtremes of the metrics.db in use, without the hours of which
// something waits for the next write.
func (w *Writer) ReadHourExtremes(from, to int64) (map[int64]HourExtremes, error) {
	db, mins := w.waitingBlocks(from, to, figures.Minute)
	_, hours := w.waitingBlocks(from, to, figures.Hour)
	if db == nil {
		return nil, nil
	}
	out, err := db.ReadHourExtremes(from, to)
	for ts := range mins {
		delete(out, figures.Start(ts, figures.Hour))
	}
	for ts := range hours {
		delete(out, ts)
	}
	return out, err
}
