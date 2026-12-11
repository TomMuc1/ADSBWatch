package store

import (
	"database/sql"
	"time"

	"adsbwatch/internal/daily"
)

// maxDailyHex bounds the aircraft entries waiting while metrics.db is unreachable (about
// 1.6 MB). It is separate from the other queues. The oldest are dropped first.
const maxDailyHex = 100000

// keepSlots is how long the figures per slot are kept.
const keepSlots = 31 * 24 * time.Hour

// takeDaily moves what the counter changed into the queue of the next write. The caller
// holds w.mu. Taking only right before a write keeps the counter's pending list short.
func (w *Writer) takeDaily() {
	if w.Daily == nil {
		return
	}
	ch := w.Daily.Take()
	if len(ch.Days) > 0 && w.dayq == nil {
		w.dayq = map[string]daily.Day{}
	}
	for _, d := range ch.Days {
		w.dayq[d.Date] = d // the later one has the whole figures
	}
	w.hexq = append(w.hexq, ch.Hex...)
	if n := len(w.hexq) - maxDailyHex; n > 0 {
		w.hexq = w.hexq[n:]
	}
	if len(ch.Slots) > 0 && w.slotq == nil {
		w.slotq = map[int64]daily.Slot{}
	}
	for _, s := range ch.Slots {
		w.slotq[s.TS.Unix()] = s // the later one has the whole figures
	}
	w.slothexq = append(w.slothexq, ch.SlotHex...)
	if n := len(w.slothexq) - maxDailyHex; n > 0 {
		w.slothexq = w.slothexq[n:]
	}
}

// writeDailyTx stores the waiting daily figures. Figures only grow within a day, so a row
// written before (restart, a start without metrics.db) is never lowered.
func (w *Writer) writeDailyTx(tx *sql.Tx) error {
	if len(w.dayq) > 0 {
		ins, err := tx.Prepare(`INSERT INTO days(date, messages, minutes, pos_adsb, pos_mlat,
			ac_nopos, ac_mlat, ac_adsb, range_m, b0, b1, b2, b3, b4, b5)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(date) DO UPDATE SET
			messages = max(messages, excluded.messages), minutes = max(minutes, excluded.minutes),
			pos_adsb = max(pos_adsb, excluded.pos_adsb), pos_mlat = max(pos_mlat, excluded.pos_mlat),
			ac_nopos = max(ac_nopos, excluded.ac_nopos), ac_mlat = max(ac_mlat, excluded.ac_mlat),
			ac_adsb = max(ac_adsb, excluded.ac_adsb), range_m = max(range_m, excluded.range_m),
			b0 = max(b0, excluded.b0), b1 = max(b1, excluded.b1), b2 = max(b2, excluded.b2),
			b3 = max(b3, excluded.b3), b4 = max(b4, excluded.b4), b5 = max(b5, excluded.b5)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, d := range w.dayq {
			args := []any{d.Date, d.Messages, d.Minutes, d.PosADSB, d.PosMLAT,
				d.Aircraft[daily.NoPos], d.Aircraft[daily.MLAT], d.Aircraft[daily.ADSB], d.RangeM}
			for _, b := range d.Bands {
				args = append(args, b)
			}
			if _, err := ins.Exec(args...); err != nil {
				return err
			}
		}
	}
	if len(w.hexq) > 0 {
		ins, err := tx.Prepare(`INSERT INTO day_hex(date, hex, grp) VALUES (?,?,?)
			ON CONFLICT(date, hex) DO UPDATE SET grp = max(grp, excluded.grp)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, e := range w.hexq {
			if _, err := ins.Exec(e.Date, e.Hex, e.Group); err != nil {
				return err
			}
		}
	}
	return w.writeSlotsTx(tx)
}

// writeSlotsTx stores the waiting figures per slot; like the days they are never lowered.
func (w *Writer) writeSlotsTx(tx *sql.Tx) error {
	if len(w.slotq) > 0 {
		ins, err := tx.Prepare(`INSERT INTO slots(ts, messages, minutes, pos_adsb, pos_mlat, range_m, range_ts,
			b0, b1, b2, b3, b4, b5) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(ts) DO UPDATE SET
			messages = max(messages, excluded.messages), minutes = max(minutes, excluded.minutes),
			pos_adsb = max(pos_adsb, excluded.pos_adsb), pos_mlat = max(pos_mlat, excluded.pos_mlat),
			range_ts = CASE WHEN excluded.range_m > range_m THEN excluded.range_ts ELSE range_ts END,
			range_m = max(range_m, excluded.range_m),
			b0 = max(b0, excluded.b0), b1 = max(b1, excluded.b1), b2 = max(b2, excluded.b2),
			b3 = max(b3, excluded.b3), b4 = max(b4, excluded.b4), b5 = max(b5, excluded.b5)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, s := range w.slotq {
			var rts int64
			if !s.RangeTS.IsZero() {
				rts = s.RangeTS.Unix()
			}
			args := []any{s.TS.Unix(), s.Messages, s.Minutes, s.PosADSB, s.PosMLAT, s.RangeM, rts}
			for _, b := range s.Bands {
				args = append(args, b)
			}
			if _, err := ins.Exec(args...); err != nil {
				return err
			}
		}
	}
	if len(w.slothexq) > 0 {
		ins, err := tx.Prepare(`INSERT INTO slot_hex(ts, hex, grp) VALUES (?,?,?)
			ON CONFLICT(ts, hex) DO UPDATE SET grp = max(grp, excluded.grp)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, e := range w.slothexq {
			if _, err := ins.Exec(e.TS.Unix(), e.Hex, e.Group); err != nil {
				return err
			}
		}
	}
	return nil
}

// RestoreDaily gives the counter the figures of the current day from metrics.db, so a
// restart continues the day. Without metrics.db it does nothing; without a row for the day
// (e.g. after the file was cleared or replaced) the counter starts empty. Call it before
// the first value is counted.
func (w *Writer) RestoreDaily(now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.Daily == nil || w.mdb == nil {
		return nil
	}
	return w.restoreDaily(now)
}

func (w *Writer) restoreDaily(now time.Time) error {
	date := w.Daily.Current(now).Date
	d := daily.Day{Date: date}
	var nop, mlat, adsb int
	err := w.mdb.SQL.QueryRow(`SELECT messages, minutes, pos_adsb, pos_mlat, ac_nopos, ac_mlat, ac_adsb,
		range_m, b0, b1, b2, b3, b4, b5 FROM days WHERE date = ?`, date).Scan(&d.Messages, &d.Minutes,
		&d.PosADSB, &d.PosMLAT, &nop, &mlat, &adsb, &d.RangeM,
		&d.Bands[0], &d.Bands[1], &d.Bands[2], &d.Bands[3], &d.Bands[4], &d.Bands[5])
	if err == sql.ErrNoRows {
		w.Daily.Reset()
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := w.mdb.SQL.Query(`SELECT hex, grp FROM day_hex WHERE date = ?`, date)
	if err != nil {
		return err
	}
	defer rows.Close()
	hex := map[uint32]daily.Group{}
	for rows.Next() {
		var id uint32
		var g uint8
		if err := rows.Scan(&id, &g); err != nil {
			return err
		}
		hex[id] = daily.Group(g)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Daily.Restore(d, hex)
	return w.restoreSlot(now)
}

// restoreSlot gives the counter the slot of now from metrics.db; without a row it does nothing.
func (w *Writer) restoreSlot(now time.Time) error {
	ts := daily.CurrentSlot(now)
	s := daily.Slot{TS: ts}
	var rts int64
	err := w.mdb.SQL.QueryRow(`SELECT messages, minutes, pos_adsb, pos_mlat, range_m, range_ts,
		b0, b1, b2, b3, b4, b5 FROM slots WHERE ts = ?`, ts.Unix()).Scan(&s.Messages, &s.Minutes,
		&s.PosADSB, &s.PosMLAT, &s.RangeM, &rts,
		&s.Bands[0], &s.Bands[1], &s.Bands[2], &s.Bands[3], &s.Bands[4], &s.Bands[5])
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if rts != 0 {
		s.RangeTS = time.Unix(rts, 0).UTC()
	}
	rows, err := w.mdb.SQL.Query(`SELECT hex, grp FROM slot_hex WHERE ts = ?`, ts.Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	hex := map[uint32]daily.Group{}
	for rows.Next() {
		var id uint32
		var g uint8
		if err := rows.Scan(&id, &g); err != nil {
			return err
		}
		hex[id] = daily.Group(g)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Daily.RestoreSlot(s, hex)
	return nil
}
