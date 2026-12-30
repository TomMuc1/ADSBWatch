package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/safe"
)

// The rows per calendar day (qd, qd_ac; SPEC 8) are formed from q60 and q60_ac in the
// background, one day per transaction, never under the lock of the writer. meta holds how
// far they are current:
//   - qd_zone: the time zone the rows were formed in; another zone forms all days anew;
//   - qd_dirty: UTC seconds; the day containing it and all later ones are missing or out of
//     date. Every write of rows of q60 (counter, conversion) lowers it to the start of the
//     earliest row written, in the same transaction, so nothing is ever left stale.
//
// The job forms the day at the cursor, deletes the rows of the days it passes and moves the
// cursor to the next day, all in one transaction: an interruption anywhere goes on from the
// cursor. Only days that have ended are formed; the cursor waits at the running day.

const (
	metaDaysZone  = "qd_zone"
	metaDaysDirty = "qd_dirty"
)

// NumCurves is the number of derived curves with a smallest and largest hourly value per
// day, in the order of derivedKeys in internal/figures/query (messages, ADS-B and MLAT
// positions, messages per aircraft, largest and median range).
const NumCurves = 6

// Extreme is the smallest and largest value of a curve over the hours of a day and the
// number of hours that had one (N = 0: none).
type Extreme struct {
	Min, Max float64
	N        int64
}

// DayRow is a row of qd. Block holds the sums: TS is the start of the day (UTC seconds),
// Span its length, the minutes with messages are in ExtraMin (Mask is empty), Ac holds only
// the best group of each aircraft (qd_ac). DirHist, SingleMsg and SinglePos are only stored
// when the day has rows of version 2 (FirstNew != 0).
type DayRow struct {
	figures.Block
	Rows     int   // rows of q60 that gave figures
	FirstNew int64 // start of the first row of version 2, 0 = none
	Ext      [NumCurves]Extreme
	DirRaw   []byte   // dir_hist not decoded (figures.EachDirHist), only with NeedDirRaw
	AcN      [3]int64 // distinct aircraft of the day by best group (index figures.Group), always read
}

// FormDay forms the row of the calendar day [from, to) from the rows read by read (q60 with
// q60_ac, ac = true; q1 for res figures.Minute), nil when no row gives figures to it. It is
// query.FormDay; the store cannot import the query.
type FormDay func(read func(from, to, res int64, ac bool) ([]*figures.Block, error), from, to int64) (*DayRow, error)

// markDays lowers qd_dirty to ts: the day containing it has to be formed again.
func markDays(tx *sql.Tx, ts int64) error {
	_, err := tx.Exec(`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE
SET value = min(CAST(value AS INTEGER), CAST(excluded.value AS INTEGER))`, metaDaysDirty, strconv.FormatInt(ts, 10))
	return err
}

// daysState reads qd_zone and qd_dirty; pending is false without qd_dirty.
func daysState(q interface {
	QueryRow(string, ...any) *sql.Row
}) (zone string, dirty int64, pending bool, err error) {
	err = q.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaDaysZone).Scan(&zone)
	if err != nil && err != sql.ErrNoRows {
		return "", 0, false, err
	}
	var v string
	switch err = q.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaDaysDirty).Scan(&v); err {
	case sql.ErrNoRows:
		return zone, 0, false, nil
	case nil:
		dirty, err = strconv.ParseInt(v, 10, 64)
		return zone, dirty, err == nil, err
	}
	return "", 0, false, err
}

// DayStep forms the next day that is missing or out of date in the zone loc, if it has
// ended by now (UTC seconds), in one transaction. more says whether another step may follow
// at once. A write of q60 in between makes the transaction fail (SQLite refuses to write on
// an outdated snapshot); the step is simply tried again.
func (d *DB) DayStep(loc *time.Location, now int64, form FormDay) (more bool, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	zone, dirty, pending, err := daysState(tx)
	if err != nil {
		return false, err
	}
	name := loc.String()
	if zone != name {
		dirty, pending = math.MinInt64, true
	}
	if !pending {
		return false, nil
	}
	s, from := int64(math.MinInt64), int64(math.MinInt64)
	if dirty != math.MinInt64 {
		s = midnight(dirty, loc)
		from = figures.Start(s, figures.Hour) // a split hour before midnight gives to the day
	}
	var first sql.NullInt64
	if err := tx.QueryRow(`SELECT min(ts) FROM q60 WHERE ts >= ?`, from).Scan(&first); err != nil {
		return false, err
	}
	del := func(lo, hi int64) error {
		for _, t := range []string{"qd", "qd_ac"} {
			if _, err := tx.Exec(`DELETE FROM `+t+` WHERE day >= ? AND day < ?`, lo, hi); err != nil {
				return err
			}
		}
		return nil
	}
	state := func(next *int64) error {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, metaDaysZone, name); err != nil {
			return err
		}
		if next == nil {
			_, err := tx.Exec(`DELETE FROM meta WHERE key = ?`, metaDaysDirty)
			return err
		}
		_, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, metaDaysDirty,
			strconv.FormatInt(*next, 10))
		return err
	}
	if !first.Valid { // no rows from s on: no days either
		if err := del(s, math.MaxInt64); err != nil {
			return false, err
		}
		if err := state(nil); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	ds := s
	if first.Int64 >= s {
		ds = midnight(first.Int64, loc)
	}
	de := nextMidnight(ds, loc)
	if de > now { // the running day: wait for its end
		if zone == name && dirty == ds {
			return false, nil
		}
		if err := del(s, ds); err != nil {
			return false, err
		}
		if err := state(&ds); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	row, err := form(func(f, t, res int64, ac bool) ([]*figures.Block, error) {
		return readBlocks(tx, f, t, res, needAc(ac))
	}, ds, de)
	if err != nil {
		return false, err
	}
	if err := del(s, de); err != nil {
		return false, err
	}
	if row != nil && row.Rows > 0 {
		if err := writeDayTx(tx, row); err != nil {
			return false, err
		}
	}
	if err := state(&de); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func writeDayTx(tx *sql.Tx, r *DayRow) error {
	var grp [3]int64
	for _, a := range r.Ac {
		if a.Grp <= figures.ADSB {
			grp[a.Grp]++
		}
	}
	var rts, dir, smsg, spos, firstNew any
	if !math.IsNaN(r.RangeMaxM) {
		rts = r.RangeMaxTS
	}
	if r.FirstNew != 0 {
		dir, smsg, spos, firstNew = nullBlob(figures.EncodeDirHist(r.DirHist)), r.SingleMsg, r.SinglePos, r.FirstNew
	}
	args := []any{r.TS, r.Span, boolInt(r.Old), r.Minutes(), r.Messages, r.PosADSB, r.PosMLAT,
		nullBlob(figures.EncodeHist(r.Hist)), nullF(r.RangeMaxM), rts, dir, smsg, spos,
		nullBlob(figures.EncodeVals(&r.Vals)), grp[figures.ADSB], grp[figures.MLAT], grp[figures.NoPos]}
	for _, e := range r.Ext {
		if e.N > 0 {
			args = append(args, e.Min, e.Max)
		} else {
			args = append(args, nil, nil)
		}
	}
	for _, e := range r.Ext {
		args = append(args, e.N)
	}
	args = append(args, r.Rows, firstNew)
	if _, err := tx.Exec(`INSERT INTO qd(day, span_s, old, minutes, messages, pos_adsb, pos_mlat, hist,
range_max_m, range_max_ts, dir_hist, single_msg, single_pos, vals, ac_adsb, ac_mlat, ac_nopos,
msgs_min, msgs_max, pos_adsb_min, pos_adsb_max, pos_mlat_min, pos_mlat_max, per_ac_min, per_ac_max,
range_max_min, range_max_max, range_med_min, range_med_max,
msgs_n, pos_adsb_n, pos_mlat_n, per_ac_n, range_max_n, range_med_n, row_count, first_new)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, args...); err != nil {
		return err
	}
	return writeAcTx(tx, "qd_ac", "day", r.TS, figures.EncodeAc(r.Ac, r.TS, true))
}

// DayRows are the rows of qd of a span and how far they are current.
type DayRows struct {
	Rows    []*DayRow
	Zone    string // the time zone they were formed in, "" = none yet
	Pending bool   // the day containing Dirty and all later ones are missing or out of date
	Dirty   int64
}

// Until returns the time (UTC seconds) before which the rows are current for the zone loc:
// a day that ends at or before it has its row, or had no figures. Rows of other zones are
// never current (math.MinInt64).
func (r DayRows) Until(loc *time.Location) int64 {
	switch {
	case r.Zone != loc.String() || r.Pending && r.Dirty == math.MinInt64:
		return math.MinInt64
	case !r.Pending:
		return math.MaxInt64
	}
	return midnight(r.Dirty, loc)
}

// ReadDays returns the rows of qd of the days that start in [from, to) (UTC seconds) with the
// parts named by need (NeedAc: the aircraft of qd_ac with their group), in one snapshot with
// the state of meta.
func (d *DB) ReadDays(from, to int64, need Need) (DayRows, error) {
	var out DayRows
	tx, err := d.SQL.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if out.Zone, out.Dirty, out.Pending, err = daysState(tx); err != nil {
		return out, err
	}
	out.Rows, err = readDays(tx, from, to, need)
	return out, err
}

func readDays(db querier, from, to int64, need Need) ([]*DayRow, error) {
	col := func(n Need, name string) string {
		if need&n != 0 {
			return name
		}
		return "NULL"
	}
	rows, err := db.Query(`SELECT day, span_s, old, minutes, messages, pos_adsb, pos_mlat, `+col(NeedHist, "hist")+
		`, range_max_m, range_max_ts, `+col(NeedDir|NeedDirRaw, "dir_hist")+`, `+col(NeedDir|NeedDirRaw, "single_msg")+`, `+
		col(NeedDir|NeedDirRaw, "single_pos")+`, `+col(NeedVals, "vals")+
		`, msgs_min, msgs_max, pos_adsb_min, pos_adsb_max, pos_mlat_min, pos_mlat_max, per_ac_min, per_ac_max,
range_max_min, range_max_max, range_med_min, range_med_max,
msgs_n, pos_adsb_n, pos_mlat_n, per_ac_n, range_max_n, range_med_n, row_count, first_new,
ac_adsb, ac_mlat, ac_nopos
FROM qd WHERE day >= ? AND day < ? ORDER BY day`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DayRow
	byDay := map[int64]*DayRow{}
	for rows.Next() {
		r := &DayRow{}
		var old int
		var hist, dir, vals []byte
		var rmax sql.NullFloat64
		var rts, smsg, spos, rowCount, firstNew sql.NullInt64
		var ext [2 * NumCurves]sql.NullFloat64
		var n [NumCurves]sql.NullInt64
		dest := []any{&r.TS, &r.Span, &old, &r.ExtraMin, &r.Messages, &r.PosADSB, &r.PosMLAT, &hist, &rmax, &rts,
			&dir, &smsg, &spos, &vals}
		for i := range ext {
			dest = append(dest, &ext[i])
		}
		for i := range n {
			dest = append(dest, &n[i])
		}
		var acN [3]int64
		dest = append(dest, &rowCount, &firstNew, &acN[figures.ADSB], &acN[figures.MLAT], &acN[figures.NoPos])
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.Old = old != 0
		r.RangeMaxM = math.NaN()
		if rmax.Valid {
			r.RangeMaxM, r.RangeMaxTS = rmax.Float64, rts.Int64
		}
		// A damaged blob loses only its own quantity, as in readBlocks.
		r.Hist, _ = figures.DecodeHist(hist)
		if r.Hist == nil {
			r.Hist = map[int]int64{}
		}
		if need&NeedDir != 0 && firstNew.Valid {
			r.DirHist, _ = figures.DecodeDirHist(dir)
		}
		if need&NeedDirRaw != 0 && firstNew.Valid {
			r.DirRaw = dir
		}
		if need&NeedVals != 0 {
			r.Vals, _ = figures.DecodeVals(vals)
		}
		r.SingleMsg, r.SinglePos = smsg.Int64, spos.Int64
		for i := range r.Ext {
			if n[i].Int64 > 0 {
				r.Ext[i] = Extreme{Min: ext[2*i].Float64, Max: ext[2*i+1].Float64, N: n[i].Int64}
			}
		}
		r.Rows, r.FirstNew, r.AcN = int(rowCount.Int64), firstNew.Int64, acN
		out = append(out, r)
		byDay[r.TS] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if need&NeedAc == 0 || len(out) == 0 {
		return out, nil
	}
	return out, eachAc(db, "qd_ac", "day", from, to, func(day int64, data []byte) (err error) {
		if r := byDay[day]; r != nil {
			r.Ac, err = figures.DecodeAc(data, day)
		}
		return err
	})
}

// DayAc is an aircraft of qd_ac over several days: its best group and the first day it
// was heard on.
type DayAc struct {
	Hex   uint32
	Grp   figures.Group
	First int64
}

// DayAircraft returns the distinct aircraft of the days that start in [from, to), counted
// from the blocks of qd_ac, one day after the other. The best groups are held in an array of
// two bits per possible address (8 MB, 0 = not heard, else group + 1): over months far faster
// than a map.
func (d *DB) DayAircraft(from, to int64) ([]DayAc, error) {
	best := make([]uint8, figures.NumHexIDs/4)
	var out []DayAc
	add := func(day int64, hex []uint32, grp []figures.Group) error {
		for i, h := range hex {
			if h >= figures.NumHexIDs || grp[i] > figures.ADSB {
				return fmt.Errorf("aircraft block: address %x with group %d", h, grp[i])
			}
		}
		for i, h := range hex {
			b, shift := &best[h/4], h%4*2
			have, g := *b>>shift&3, uint8(grp[i])+1
			if have == 0 {
				out = append(out, DayAc{Hex: h, First: day})
			}
			if g > have {
				*b += (g - have) << shift
			}
		}
		return nil
	}
	// Unpacking the blocks takes most of the time: several processors do it, while the days are
	// still added in their order.
	type unpacked struct {
		day int64
		hex []uint32
		grp []figures.Group
		err error
	}
	var waiting []chan unpacked
	finish := func(left int) {
		for ; len(waiting) > left; waiting = waiting[1:] {
			u := <-waiting[0]
			if u.err == nil {
				u.err = add(u.day, u.hex, u.grp)
			}
			if u.err != nil {
				logDamaged("qd_ac", u.day, u.err)
			}
		}
	}
	err := eachAc(d.SQL, "qd_ac", "day", from, to, func(day int64, data []byte) error {
		data = append([]byte(nil), data...)
		c := make(chan unpacked, 1)
		safe.Go("unpack aircraft", func() {
			u := unpacked{day: day, err: errors.New("unpacking failed")} // stays if it panics
			defer func() { c <- u }()
			u.hex, u.grp, u.err = figures.DecodeAcGroups(data)
		})
		waiting = append(waiting, c)
		finish(runtime.NumCPU())
		return nil
	})
	finish(0)
	for i := range out {
		h := out[i].Hex
		out[i].Grp = figures.Group(best[h/4]>>(h%4*2)&3 - 1)
	}
	return out, err
}

// ReadDays is DB.ReadDays of the metrics.db in use (dbOK false without it). Hours waiting
// for the next write make their days out of date: Dirty is lowered to the earliest of them.
func (w *Writer) ReadDays(from, to int64, need Need) (r DayRows, dbOK bool, err error) {
	w.mu.Lock()
	db := w.mdb
	waiting := int64(math.MaxInt64)
	for _, blocks := range []map[blockKey]*figures.Block{w.blocks, w.wBlocks} { // also those just being written
		for k := range blocks {
			if k.span != figures.Minute && k.ts < waiting {
				waiting = k.ts
			}
		}
	}
	w.mu.Unlock()
	if db == nil {
		return r, false, nil
	}
	if r, err = db.ReadDays(from, to, need); err != nil {
		return r, true, err
	}
	if waiting != math.MaxInt64 && (!r.Pending || waiting < r.Dirty) {
		r.Pending, r.Dirty = true, waiting
	}
	return r, true, nil
}

// DayAircraft is DB.DayAircraft of the metrics.db in use (dbOK false without it).
func (w *Writer) DayAircraft(from, to int64) (ac []DayAc, dbOK bool, err error) {
	w.mu.Lock()
	db := w.mdb
	w.mu.Unlock()
	if db == nil {
		return nil, false, nil
	}
	ac, err = db.DayAircraft(from, to)
	return ac, true, err
}

// dayJob is the background job that forms the rows per day (FormDay set).
type dayJob struct {
	kick, stop, done chan struct{}
}

// kickDays wakes the job, starting it on first use. The caller holds w.mu.
func (w *Writer) kickDays() {
	if w.FormDay == nil {
		return
	}
	if w.days == nil {
		w.days = &dayJob{kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
		go w.runDays(w.days)
	}
	select {
	case w.days.kick <- struct{}{}:
	default:
	}
}

// stopDays ends the job after its current step. The caller must not hold w.mu.
func (w *Writer) stopDays() {
	w.mu.Lock()
	j := w.days
	w.days = nil
	w.mu.Unlock()
	if j != nil {
		close(j.stop)
		<-j.done
	}
}

// dayRetry is how often the job looks again without being woken: the end of a day, a new
// time zone in the settings, a step that failed.
const dayRetry = time.Minute

// panicRest is the pause of the job after a panic: the same data would cause it again.
var panicRest = time.Hour

func (w *Writer) runDays(j *dayJob) {
	defer close(j.done)
	tick := time.NewTicker(dayRetry)
	defer tick.Stop()
	var lastErr string
	var rest time.Time
	for {
	steps:
		for {
			select {
			case <-j.stop:
				return
			default:
			}
			w.mu.Lock()
			db := w.mdb
			w.mu.Unlock()
			if db == nil {
				break
			}
			if time.Now().Before(rest) {
				break
			}
			var more bool
			var err error
			if safe.Do("figures per day", func() {
				more, err = db.DayStep(w.dayLoc(), w.now().Unix(), w.FormDay)
				if err == nil && !more && w.FormHour != nil {
					more, err = db.HourStep(w.now().Unix(), w.FormHour)
				}
			}) {
				rest = time.Now().Add(panicRest)
				break
			}
			switch {
			case err != nil:
				if s := err.Error(); s != lastErr {
					w.logf("figures per day: %v (tried again later)", err)
					lastErr = s
				}
				break steps
			case !more:
				lastErr = ""
				break steps
			}
		}
		select {
		case <-j.stop:
			return
		case <-j.kick:
		case <-tick.C:
		}
	}
}

// dayLoc is the time zone of the settings (nil = time.Local, as for the conversion).
func (w *Writer) dayLoc() *time.Location {
	if w.Loc != nil {
		if l := w.Loc(); l != nil {
			return l
		}
	}
	return time.Local
}
