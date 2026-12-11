package store

import (
	"time"

	"adsbwatch/internal/daily"
)

// DaysResult is what ReadDays returns.
type DaysResult struct {
	Days     []daily.Day       // days with figures in the range, oldest first
	Distinct [daily.Groups]int // distinct aircraft over the whole range by best group
	Since    string            // the first day with figures at all ("" = none)
	DBOK     bool              // metrics.db was readable; otherwise only what waits for the next write
}

// ReadDays reads the daily figures of the days from to (both included, daily.DateFormat).
// Like the other readers it never writes: what the counter changed since the last write is
// taken over from the counter into the queue and read from there.
func (w *Writer) ReadDays(from, to string) (DaysResult, error) {
	w.mu.Lock()
	w.takeDaily()
	db := w.mdb
	dayq := make(map[string]daily.Day, len(w.dayq))
	for k, v := range w.dayq {
		dayq[k] = v
	}
	hexq := append([]daily.HexEntry(nil), w.hexq...)
	w.mu.Unlock()

	res := DaysResult{DBOK: db != nil}
	days := map[string]daily.Day{}
	hex := map[uint32]daily.Group{}
	if db != nil {
		rows, err := db.SQL.Query(`SELECT date, messages, minutes, pos_adsb, pos_mlat, ac_nopos, ac_mlat, ac_adsb,
			range_m, b0, b1, b2, b3, b4, b5 FROM days WHERE date >= ? AND date <= ? ORDER BY date`, from, to)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var d daily.Day
			if err := rows.Scan(&d.Date, &d.Messages, &d.Minutes, &d.PosADSB, &d.PosMLAT,
				&d.Aircraft[daily.NoPos], &d.Aircraft[daily.MLAT], &d.Aircraft[daily.ADSB], &d.RangeM,
				&d.Bands[0], &d.Bands[1], &d.Bands[2], &d.Bands[3], &d.Bands[4], &d.Bands[5]); err != nil {
				rows.Close()
				return res, err
			}
			days[d.Date] = d
		}
		if err := rows.Close(); err != nil {
			return res, err
		}
		hr, err := db.SQL.Query(`SELECT hex, MAX(grp) FROM day_hex WHERE date >= ? AND date <= ? GROUP BY hex`, from, to)
		if err != nil {
			return res, err
		}
		for hr.Next() {
			var id uint32
			var g uint8
			if err := hr.Scan(&id, &g); err != nil {
				hr.Close()
				return res, err
			}
			hex[id] = daily.Group(g)
		}
		if err := hr.Close(); err != nil {
			return res, err
		}
		var since *string
		if err := db.SQL.QueryRow(`SELECT MIN(date) FROM days`).Scan(&since); err != nil {
			return res, err
		}
		if since != nil {
			res.Since = *since
		}
	}
	// What waits is newer than the file, or the same; a write between taking the queue and
	// reading the file can only make the file newer, so every figure takes the larger one.
	for date, q := range dayq {
		if res.Since == "" || date < res.Since {
			res.Since = date
		}
		if date >= from && date <= to {
			days[date] = maxDay(days[date], q)
		}
	}
	for _, e := range hexq {
		if e.Date >= from && e.Date <= to && e.Group > hex[e.Hex] {
			hex[e.Hex] = e.Group
		}
	}
	for _, d := range days {
		res.Days = append(res.Days, d)
	}
	sortDays(res.Days)
	for _, g := range hex {
		if g < daily.Groups {
			res.Distinct[g]++
		}
	}
	return res, nil
}

func sortDays(d []daily.Day) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j].Date < d[j-1].Date; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

// maxDay returns the larger of each figure of a and b (figures only grow within a day).
func maxDay(a, b daily.Day) daily.Day {
	if a.Date == "" {
		return b
	}
	m := func(x, y int64) int64 {
		if y > x {
			return y
		}
		return x
	}
	a.Messages, a.PosADSB, a.PosMLAT = m(a.Messages, b.Messages), m(a.PosADSB, b.PosADSB), m(a.PosMLAT, b.PosMLAT)
	a.Minutes = int(m(int64(a.Minutes), int64(b.Minutes)))
	for i := range a.Aircraft {
		a.Aircraft[i] = int(m(int64(a.Aircraft[i]), int64(b.Aircraft[i])))
	}
	for i := range a.Bands {
		a.Bands[i] = m(a.Bands[i], b.Bands[i])
	}
	if b.RangeM > a.RangeM {
		a.RangeM = b.RangeM
	}
	return a
}

// WindowResult is what ReadWindow returns: the figures of all slots in a window.
type WindowResult struct {
	Messages int64
	Minutes  int // minutes with messages
	PosADSB  int64
	PosMLAT  int64
	Distinct [daily.Groups]int // distinct aircraft over the window by best group
	RangeM   float64           // largest plausible ADS-B distance, 0 if none
	RangeTS  time.Time         // when that position was taken; zero if none
	Bands    [daily.NumBands]int64
	Slots    int       // slots with figures in the window
	Since    time.Time // start of the first slot with figures at all (zero = none)
	DBOK     bool      // metrics.db was readable; otherwise only what waits for the next write
}

// ReadWindow adds up the slots that start in [from, to]. Like ReadDays it never writes:
// what the counter changed since the last write is taken over into the queue and read from
// there (the running slot is part of it).
func (w *Writer) ReadWindow(from, to time.Time) (WindowResult, error) {
	w.mu.Lock()
	w.takeDaily()
	db := w.mdb
	slotq := make(map[int64]daily.Slot, len(w.slotq))
	for k, v := range w.slotq {
		slotq[k] = v
	}
	hexq := append([]daily.SlotHex(nil), w.slothexq...)
	w.mu.Unlock()

	f, t := from.Unix(), to.Unix()
	res := WindowResult{DBOK: db != nil}
	slots := map[int64]daily.Slot{}
	hex := map[uint32]daily.Group{}
	var since int64
	if db != nil {
		rows, err := db.SQL.Query(`SELECT ts, messages, minutes, pos_adsb, pos_mlat, range_m, range_ts,
			b0, b1, b2, b3, b4, b5 FROM slots WHERE ts >= ? AND ts <= ?`, f, t)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var s daily.Slot
			var ts, rts int64
			if err := rows.Scan(&ts, &s.Messages, &s.Minutes, &s.PosADSB, &s.PosMLAT, &s.RangeM, &rts,
				&s.Bands[0], &s.Bands[1], &s.Bands[2], &s.Bands[3], &s.Bands[4], &s.Bands[5]); err != nil {
				rows.Close()
				return res, err
			}
			s.TS = time.Unix(ts, 0).UTC()
			if rts != 0 {
				s.RangeTS = time.Unix(rts, 0).UTC()
			}
			slots[ts] = s
		}
		if err := rows.Close(); err != nil {
			return res, err
		}
		hr, err := db.SQL.Query(`SELECT hex, MAX(grp) FROM slot_hex WHERE ts >= ? AND ts <= ? GROUP BY hex`, f, t)
		if err != nil {
			return res, err
		}
		for hr.Next() {
			var id uint32
			var g uint8
			if err := hr.Scan(&id, &g); err != nil {
				hr.Close()
				return res, err
			}
			hex[id] = daily.Group(g)
		}
		if err := hr.Close(); err != nil {
			return res, err
		}
		var first *int64
		if err := db.SQL.QueryRow(`SELECT MIN(ts) FROM slots`).Scan(&first); err != nil {
			return res, err
		}
		if first != nil {
			since = *first
		}
	}
	// What waits is newer than the file or the same; every figure takes the larger one.
	for ts, q := range slotq {
		if since == 0 || ts < since {
			since = ts
		}
		if ts >= f && ts <= t {
			slots[ts] = maxSlot(slots[ts], q)
		}
	}
	for _, e := range hexq {
		if ts := e.TS.Unix(); ts >= f && ts <= t && e.Group > hex[e.Hex] {
			hex[e.Hex] = e.Group
		}
	}
	for _, s := range slots {
		res.Slots++
		res.Messages += s.Messages
		res.Minutes += s.Minutes
		res.PosADSB += s.PosADSB
		res.PosMLAT += s.PosMLAT
		for i, b := range s.Bands {
			res.Bands[i] += b
		}
		if s.RangeM > res.RangeM {
			res.RangeM, res.RangeTS = s.RangeM, s.RangeTS
		}
	}
	for _, g := range hex {
		if g < daily.Groups {
			res.Distinct[g]++
		}
	}
	if since != 0 {
		res.Since = time.Unix(since, 0).UTC()
	}
	return res, nil
}

// maxSlot returns the larger of each figure of a and b (figures only grow within a slot).
func maxSlot(a, b daily.Slot) daily.Slot {
	if a.TS.IsZero() {
		return b
	}
	if b.Messages > a.Messages {
		a.Messages = b.Messages
	}
	if b.Minutes > a.Minutes {
		a.Minutes = b.Minutes
	}
	if b.PosADSB > a.PosADSB {
		a.PosADSB = b.PosADSB
	}
	if b.PosMLAT > a.PosMLAT {
		a.PosMLAT = b.PosMLAT
	}
	for i := range a.Bands {
		if b.Bands[i] > a.Bands[i] {
			a.Bands[i] = b.Bands[i]
		}
	}
	if b.RangeM > a.RangeM {
		a.RangeM, a.RangeTS = b.RangeM, b.RangeTS
	}
	return a
}
