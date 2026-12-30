package store

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
)

// The conversion of the figures of version 1.x (tables days, day_hex, slots, slot_hex and
// metrics of metrics.db) into rows of the core of version 2 with old = 1 (SPEC 8).
// Every quantity is kept for every time exactly once, in the finest form there is:
//   - slots (5 min, last 31 days) become rows of q60, twelve to an hour; days the slots cover
//     only in part (the first one) and all days before become one row per day, its start
//     the midnight in the time zone of the settings at the conversion;
//   - the distance bands b0..b5 become one bin of hist at the lower limit of the band;
//   - metrics (1 min for 48 hours, 5 min for 30 days, 1 hour before) become vals of the q60
//     row of their hour, the finest resolution there is for that hour; minutes also become
//     q1 rows holding only vals (their counts are in the q60 rows);
//   - a mean of the old values counts as sum = mean × minutes of its period, count = minutes.
//
// Old figures from the first period of the core of version 2 on (cut) are left out: the new
// rows have them in finer form. Without new rows cut is the start of the current hour.
// The conversion runs in one transaction and drops the old tables at its end; when it fails,
// everything stays as it was and it is tried again later.

// The resolutions of the table metrics of 1.x, in seconds.
const (
	oldResMinute = 60
	oldRes5Min   = 5 * 60
	oldResHour   = 60 * 60
)

// oldTables are the tables of the figures of 1.x in metrics.db, dropped after the conversion.
var oldTables = []string{"days", "day_hex", "slots", "slot_hex", "metrics"}

// hasTable reports whether db has a table of that name.
func hasTable(db interface {
	QueryRow(query string, args ...any) *sql.Row
}, name string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// bandBins are the bins of hist that take the old distance bands (lower limits 0, 80, 160,
// 240, 320, 400 km).
var bandBins = [6]int{
	figures.Bin(0), figures.Bin(80e3), figures.Bin(160e3), figures.Bin(240e3), figures.Bin(320e3), figures.Bin(400e3),
}

// derivedKey reports the keys of metrics.Key the core of version 2 does not store as values:
// they are worked out from the sums (messages and positions per second and aircraft) or
// from hist (range), SPEC 8. Their old values are dropped.
func derivedKey(k int) bool {
	switch {
	case k == int(metrics.Msgs), k == int(metrics.MsgsPerAc), k == int(metrics.RangeMax),
		k == int(metrics.RangeMed), k == int(metrics.Positions), k == int(metrics.PosADSB),
		k == int(metrics.PosMLAT):
		return true
	case k >= int(metrics.RangeDir) && k < int(metrics.RangeDir)+metrics.Sectors:
		return true
	}
	return false
}

// ConvertResult tells what a conversion did.
type ConvertResult struct {
	Days, Hours, Minutes int   // rows written to q60 (days, hours) and q1
	CountStart           int64 // start of counting taken from the old figures (0 = none)
}

// Any reports whether old figures were converted.
func (r ConvertResult) Any() bool { return r.Days+r.Hours+r.Minutes > 0 }

// oldSchema are the tables of the figures of 1.x as metricsMigrations v1 to v3 created them.
// A conversion creates the missing ones first, so it can read a file that has only some of
// them (the move of an old overflight database brings back the table metrics alone).
const oldSchema = `CREATE TABLE IF NOT EXISTS metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS days(date TEXT PRIMARY KEY, messages INTEGER NOT NULL, minutes INTEGER NOT NULL,
pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL,
ac_nopos INTEGER NOT NULL, ac_mlat INTEGER NOT NULL, ac_adsb INTEGER NOT NULL, range_m REAL NOT NULL,
b0 INTEGER NOT NULL, b1 INTEGER NOT NULL, b2 INTEGER NOT NULL, b3 INTEGER NOT NULL, b4 INTEGER NOT NULL,
b5 INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS day_hex(date TEXT, hex INTEGER, grp INTEGER NOT NULL, PRIMARY KEY(date, hex)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS slots(ts INTEGER PRIMARY KEY, messages INTEGER NOT NULL, minutes INTEGER NOT NULL,
pos_adsb INTEGER NOT NULL, pos_mlat INTEGER NOT NULL, range_m REAL NOT NULL, range_ts INTEGER NOT NULL,
b0 INTEGER NOT NULL, b1 INTEGER NOT NULL, b2 INTEGER NOT NULL, b3 INTEGER NOT NULL, b4 INTEGER NOT NULL,
b5 INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS slot_hex(ts INTEGER, hex INTEGER, grp INTEGER NOT NULL, PRIMARY KEY(ts, hex)) WITHOUT ROWID;`

// HasOldTables reports whether one of the tables of version 1.x is still there.
func (d *DB) HasOldTables() (bool, error) {
	for _, t := range oldTables {
		if ok, err := hasTable(d.SQL, t); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// hasOldFigures reports whether there is anything to convert: a new metrics.db has the tables too, but empty.
func (d *DB) hasOldFigures() bool {
	for _, t := range oldTables {
		var n int
		if d.SQL.QueryRow("SELECT 1 FROM "+t+" LIMIT 1").Scan(&n) == nil {
			return true
		}
	}
	return false
}

// ConvertOld converts the figures of version 1.x (see above) and drops their tables; loc is
// the time zone of the settings, now the clock of this computer. Without old tables it does
// nothing; empty ones (a metrics.db created by the migrations) are only dropped.
func (d *DB) ConvertOld(loc *time.Location, now time.Time) (ConvertResult, error) {
	var res ConvertResult
	if ok, err := d.HasOldTables(); err != nil || !ok {
		return res, err
	}
	if loc == nil {
		loc = time.Local
	}
	tx, err := d.SQL.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(oldSchema); err != nil {
		return res, err
	}
	var rows int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM days) OR EXISTS(SELECT 1 FROM day_hex)
OR EXISTS(SELECT 1 FROM slots) OR EXISTS(SELECT 1 FROM slot_hex) OR EXISTS(SELECT 1 FROM metrics)`).Scan(&rows); err != nil {
		return res, err
	}
	if rows != 0 {
		if res, err = convertTx(tx, loc, now); err != nil {
			return ConvertResult{}, fmt.Errorf("converting the figures of 1.x: %w", err)
		}
	}
	for _, t := range oldTables {
		if _, err := tx.Exec(`DROP TABLE ` + t); err != nil {
			return ConvertResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ConvertResult{}, err
	}
	return res, nil
}

// midnight returns the start of the day of t (UTC seconds) in loc.
func midnight(t int64, loc *time.Location) int64 {
	l := time.Unix(t, 0).In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc).Unix()
}

// nextMidnight returns the start of the day after the one starting at day (UTC seconds) in loc.
func nextMidnight(day int64, loc *time.Location) int64 {
	l := time.Unix(day, 0).In(loc)
	return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc).Unix()
}

// conversion holds the rows being built.
type conversion struct {
	loc   *time.Location
	days  []*figures.Block          // by start, from days
	date  map[string]*figures.Block // the same by date
	hours map[int64]*figures.Block  // by start
	mins  map[int64]*figures.Block  // q1, by start
	skip  map[int64]bool            // q60 rows that exist already: not written again, nor their aircraft
}

// row returns the q60 row that holds the hour starting at h: the day row that contains it,
// else the hour row, created if needed.
func (c *conversion) row(h int64) *figures.Block {
	if b := c.hours[h]; b != nil {
		return b
	}
	i := sort.Search(len(c.days), func(i int) bool { return c.days[i].TS > h }) - 1
	if i >= 0 && h < c.days[i].TS+c.days[i].Span {
		return c.days[i]
	}
	b := oldBlock(h, figures.Hour)
	c.hours[h] = b
	return b
}

// hour returns the hour row starting at h, created if needed. In a time zone with half
// hours the first one may begin before the end of the last day row: it holds only the
// slots from the start of the first day on.
func (c *conversion) hour(h int64) *figures.Block {
	b := c.hours[h]
	if b == nil {
		b = oldBlock(h, figures.Hour)
		c.hours[h] = b
	}
	return b
}

func oldBlock(ts, span int64) *figures.Block {
	b := figures.NewBlock(ts, span)
	b.Old, b.DirHist = true, nil
	return b
}

// addOld adds the counts of a day or slot to b; mask places its minutes from minute off on.
func addOld(b *figures.Block, off, minutes, msgs, pa, pm int64, rangeM float64, rangeTS int64, bands [6]int64) {
	if lim := b.Span/figures.Minute - off; minutes > lim {
		minutes = lim
	}
	for i := int64(0); i < minutes; i++ {
		b.Mask.Set(int(off + i))
	}
	b.Messages += msgs
	b.PosADSB += pa
	b.PosMLAT += pm
	for i, n := range bands {
		if n > 0 {
			b.Hist[bandBins[i]] += n
		}
	}
	if rangeM > 0 && (math.IsNaN(b.RangeMaxM) || rangeM > b.RangeMaxM) {
		b.RangeMaxM, b.RangeMaxTS = rangeM, rangeTS
	}
}

// addVals adds one old record of values covering minutes minutes to v.
func addVals(v *[metrics.NumKeys]figures.Val, data []byte, minutes int64) {
	old := metrics.Decode(data)
	for k, x := range old {
		if !x.OK() || derivedKey(k) {
			continue
		}
		v[k].Add(figures.Val{Sum: float64(x.Avg) * float64(minutes), N: minutes, Min: x.Min, Max: x.Max})
	}
}

func convertTx(tx *sql.Tx, loc *time.Location, now time.Time) (ConvertResult, error) {
	var res ConvertResult
	c := &conversion{loc: loc, date: map[string]*figures.Block{}, hours: map[int64]*figures.Block{},
		mins: map[int64]*figures.Block{}}

	// cut: the first period counted by version 2.
	cut := figures.Start(now.Unix(), figures.Hour)
	for _, q := range []string{`SELECT MIN(ts) FROM q60 WHERE old = 0`, `SELECT MIN(ts) FROM q1 WHERE old = 0`} {
		var ts sql.NullInt64
		if err := tx.QueryRow(q).Scan(&ts); err != nil {
			return res, err
		}
		if ts.Valid && figures.Start(ts.Int64, figures.Hour) < cut {
			cut = figures.Start(ts.Int64, figures.Hour)
		}
	}

	// Slots are taken from the first day they cover whole (or from the day of cut); days
	// before become day rows.
	var slotStart sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(ts) FROM slots WHERE ts < ?`, cut).Scan(&slotStart); err != nil {
		return res, err
	}
	dayLimit := midnight(cut, loc)
	if slotStart.Valid {
		first := midnight(slotStart.Int64, loc)
		if first != slotStart.Int64 {
			first = nextMidnight(first, loc)
		}
		if first < dayLimit {
			dayLimit = first
		}
	}

	if err := c.readDays(tx, dayLimit); err != nil {
		return res, err
	}
	if err := c.readSlots(tx, dayLimit, cut); err != nil {
		return res, err
	}
	if err := c.readMetrics(tx, cut); err != nil {
		return res, err
	}

	// Start of counting: the first slot, or the first day row if the slots begin later.
	switch {
	case len(c.days) > 0:
		res.CountStart = c.days[0].TS
		if slotStart.Valid && midnight(slotStart.Int64, loc) == c.days[0].TS {
			res.CountStart = slotStart.Int64
		}
	case slotStart.Valid:
		res.CountStart = slotStart.Int64
	}

	// Periods that have a row already (an earlier conversion, or counted by version 2) stay as they are.
	if err := c.dropExisting(tx); err != nil {
		return res, err
	}
	bs := make([]*figures.Block, 0, len(c.days)+len(c.hours)+len(c.mins))
	bs = append(bs, c.days...)
	for _, b := range c.hours {
		bs = append(bs, b)
	}
	for _, b := range c.mins {
		bs = append(bs, b)
	}
	if err := writeBlocksTx(tx, bs); err != nil {
		return res, err
	}
	if err := c.writeAircraft(tx, dayLimit, cut); err != nil {
		return res, err
	}
	if res.CountStart != 0 {
		// The older start wins, also over one the service of version 2 set at its first start.
		if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES (?1, ?2) ON CONFLICT(key) DO UPDATE SET
value = CASE WHEN CAST(value AS INTEGER) > ?3 THEN excluded.value ELSE value END`,
			metaCountStart, strconv.FormatInt(res.CountStart, 10), res.CountStart); err != nil {
			return res, err
		}
	}
	res.Days, res.Hours, res.Minutes = len(c.days), len(c.hours), len(c.mins)
	return res, nil
}

// dropExisting removes from the rows to write those of periods that exist in q60 or q1.
func (c *conversion) dropExisting(tx *sql.Tx) error {
	has := func(table string, ts int64) (bool, error) {
		var n int
		err := tx.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE ts = ?`, ts).Scan(&n)
		return n > 0, err
	}
	c.skip = map[int64]bool{}
	days := c.days[:0]
	for _, b := range c.days {
		ok, err := has("q60", b.TS)
		if err != nil {
			return err
		}
		if ok {
			c.skip[b.TS] = true
		} else {
			days = append(days, b)
		}
	}
	c.days = days
	for ts := range c.hours {
		ok, err := has("q60", ts)
		if err != nil {
			return err
		}
		if ok {
			c.skip[ts] = true
			delete(c.hours, ts)
		}
	}
	for ts := range c.mins {
		ok, err := has("q1", ts)
		if err != nil {
			return err
		}
		if ok {
			delete(c.mins, ts)
		}
	}
	return nil
}

// dayRow returns the row of the day date (JJJJ-MM-TT in loc), creating it, or nil if the day
// does not end by limit or the date cannot be read.
func (c *conversion) dayRow(date string, limit int64) *figures.Block {
	if b := c.date[date]; b != nil {
		return b
	}
	t, err := time.ParseInLocation("2006-01-02", date, c.loc)
	if err != nil {
		return nil
	}
	start := t.Unix()
	end := nextMidnight(start, c.loc)
	if end > limit {
		return nil
	}
	b := oldBlock(start, end-start)
	c.date[date] = b
	c.days = append(c.days, b)
	return b
}

func (c *conversion) readDays(tx *sql.Tx, limit int64) error {
	rows, err := tx.Query(`SELECT date, messages, minutes, pos_adsb, pos_mlat, range_m, b0, b1, b2, b3, b4, b5
FROM days ORDER BY date`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var date string
		var msgs, minutes, pa, pm int64
		var rangeM float64
		var bands [6]int64
		if err := rows.Scan(&date, &msgs, &minutes, &pa, &pm, &rangeM,
			&bands[0], &bands[1], &bands[2], &bands[3], &bands[4], &bands[5]); err != nil {
			return err
		}
		if b := c.dayRow(date, limit); b != nil {
			// The old days do not know when their largest range was: the start of the day.
			addOld(b, 0, minutes, msgs, pa, pm, rangeM, b.TS, bands)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	// Aircraft of days without a row of figures still get one, so they are not lost.
	rows, err = tx.Query(`SELECT DISTINCT date FROM day_hex`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			return err
		}
		c.dayRow(date, limit)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Slice(c.days, func(i, j int) bool { return c.days[i].TS < c.days[j].TS })
	return nil
}

func (c *conversion) readSlots(tx *sql.Tx, from, to int64) error {
	rows, err := tx.Query(`SELECT ts, messages, minutes, pos_adsb, pos_mlat, range_m, range_ts,
b0, b1, b2, b3, b4, b5 FROM slots WHERE ts >= ? AND ts < ?`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ts, msgs, minutes, pa, pm, rangeTS int64
		var rangeM float64
		var bands [6]int64
		if err := rows.Scan(&ts, &msgs, &minutes, &pa, &pm, &rangeM, &rangeTS,
			&bands[0], &bands[1], &bands[2], &bands[3], &bands[4], &bands[5]); err != nil {
			return err
		}
		h := figures.Start(ts, figures.Hour)
		b := c.hour(h)
		if minutes > 5 {
			minutes = 5 // a slot has five minutes (the old counter could count one twice, F3)
		}
		addOld(b, (ts-h)/figures.Minute, minutes, msgs, pa, pm, rangeM, rangeTS, bands)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	rows, err = tx.Query(`SELECT DISTINCT ts FROM slot_hex WHERE ts >= ? AND ts < ?`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return err
		}
		c.hour(figures.Start(ts, figures.Hour))
	}
	return rows.Err()
}

// readMetrics takes the old values before cut: for each hour the finest resolution there is.
func (c *conversion) readMetrics(tx *sql.Tx, cut int64) error {
	finest := map[int64]int64{} // hour start -> finest resolution with records, s
	rows, err := tx.Query(`SELECT DISTINCT res, ts / 3600000 FROM metrics WHERE res < ? AND ts < ?`,
		oldResHour, cut*1000)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r, h int64
		if err := rows.Scan(&r, &h); err != nil {
			rows.Close()
			return err
		}
		if f, ok := finest[h*3600]; !ok || r < f {
			finest[h*3600] = r
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = tx.Query(`SELECT res, ts, data FROM metrics WHERE ts < ? ORDER BY ts`, cut*1000)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r, ms int64
		var data []byte
		if err := rows.Scan(&r, &ms, &data); err != nil {
			return err
		}
		ts := ms / 1000
		h := figures.Start(ts, figures.Hour)
		if r == oldResMinute {
			m := oldBlock(figures.Start(ts, figures.Minute), figures.Minute)
			if have := c.mins[m.TS]; have != nil {
				m = have
			}
			addVals(&m.Vals, data, 1)
			c.mins[m.TS] = m
		}
		want, ok := finest[h]
		if !ok {
			want = oldResHour
		}
		if r != want {
			continue
		}
		b := c.row(h)
		addVals(&b.Vals, data, r/60)
	}
	return rows.Err()
}

// writeAircraft copies the aircraft of the converted days and hours to q60_ac (only grp is
// known; values per aircraft stay empty). It reads in order of time and holds one period at a time.
func (c *conversion) writeAircraft(tx *sql.Tx, from, to int64) error {
	var ts int64
	ac := map[uint32]*figures.Ac{}
	flush := func() error {
		if len(ac) == 0 {
			return nil
		}
		err := writeAcTx(tx, "q60_ac", "ts", ts, figures.EncodeAc(ac, ts, true))
		ac = map[uint32]*figures.Ac{}
		return err
	}
	add := func(t int64, hex uint32, grp figures.Group) error {
		if t != ts {
			if err := flush(); err != nil {
				return err
			}
			ts = t
		}
		a := ac[hex]
		if a == nil {
			a = figures.NewAc()
			ac[hex] = a
		}
		if grp > a.Grp {
			a.Grp = grp
		}
		return nil
	}
	rows, err := tx.Query(`SELECT date, hex, grp FROM day_hex ORDER BY date`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var date string
		var hex uint32
		var grp figures.Group
		if err := rows.Scan(&date, &hex, &grp); err != nil {
			return err
		}
		if b := c.date[date]; b != nil && !c.skip[b.TS] {
			if err := add(b.TS, hex, grp); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	rows, err = tx.Query(`SELECT ts, hex, grp FROM slot_hex WHERE ts >= ? AND ts < ? ORDER BY ts`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var slot int64
		var hex uint32
		var grp figures.Group
		if err := rows.Scan(&slot, &hex, &grp); err != nil {
			return err
		}
		if h := figures.Start(slot, figures.Hour); !c.skip[h] {
			if err := add(h, hex, grp); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

// convertRetry is how long the writer waits before it tries a failed conversion again.
const convertRetry = time.Hour

// location returns the time zone of the settings.
func (w *Writer) location() *time.Location {
	if w.Loc != nil && w.Loc() != nil {
		return w.Loc()
	}
	return time.Local
}

// converted notes the outcome of a conversion of the figures of 1.x in the open metrics.db.
// The caller holds w.mu. A failure leaves the file as it was; the pages show ConvertError.
func (w *Writer) converted(now time.Time, res ConvertResult, err error) {
	w.m.convertTry = now
	if err != nil {
		w.logf("figures: %v (the old figures stay, tried again later)", err)
		if w.m.convertErr == nil {
			w.sysEvent(now, "error", i18n.PackKey("event.figures_convert_failed", "error", err))
		}
		w.m.convertErr = err
		return
	}
	w.m.convertErr = nil
	if res.Any() {
		w.sysEvent(now, "info", i18n.PackKey("event.figures_converted", "days", res.Days, "hours", res.Hours))
	}
}

// prepareSoon: preparing the statistics takes less than this after an ordinary write.
const prepareSoon = 3 * time.Second

// Work says what goes on in the background after an update: the figures of 1.x are being converted, or are
// going to be, and the statistics are being prepared, which can take many minutes.
func (w *Writer) Work() (converting, preparing bool) {
	w.mu.Lock()
	db, mdb := w.db, w.mdb
	converting = w.m.converting
	first := w.m.convertTry.IsZero()
	w.mu.Unlock()
	if !converting && first && mdb != nil {
		converting = mdb.hasOldFigures()
	}
	if db != nil && db.names.preparing.Load() {
		preparing = time.Since(time.UnixMilli(db.names.since.Load())) > prepareSoon
	}
	return converting, preparing
}

// ConvertError returns the error of the last conversion of the figures of 1.x, packed
// (i18n.Pack), or "" if it succeeded or did not run.
func (w *Writer) ConvertError() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m.convertErr == nil {
		return ""
	}
	return i18n.Pack(i18n.E("err.figures.convert", "error", w.m.convertErr))
}
