package query

import (
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/store"
)

var (
	_ Source     = (*store.Writer)(nil)
	_ DaySource  = (*store.Writer)(nil)
	_ SumSource  = (*store.Writer)(nil)
	_ HourSource = (*store.Writer)(nil)
)

// The curves of a row of qd follow derivedKeys.
var _ [numDerived]struct{} = [store.NumCurves]struct{}{}

// readFunc is a Source over a function (the transaction of store.DB.DayStep).
type readFunc func(from, to, res int64, ac bool) ([]*figures.Block, error)

func (f readFunc) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	bs, err := f(from, to, res, need&store.NeedAc != 0)
	return bs, true, err
}

func (f readFunc) CountStart() (int64, error) { return 0, nil }

// dayNow is the clock FormDay gathers with: far later than any row, so that every hour
// counts as one whose minute rows are gone. A split hour is then always divided by its
// min_mask, and a row of qd stays the same however old it gets (SPEC 8).
const dayNow = int64(1) << 50

// FormDay forms the row of qd for the calendar day [from, to) (store.FormDay) from the rows
// read by read, by the rules of gather for the parts of a query: hours inside the day
// whole, hours split by its start or end by their minutes, converted rows of 1.x where they
// start. The smallest and largest values of the curves are those of its hours (days and
// weeks of Series). nil when no row gives figures to the day.
func FormDay(read func(from, to, res int64, ac bool) ([]*figures.Block, error), from, to int64) (*store.DayRow, error) {
	q := &Q{Src: readFunc(read)}
	g, err := q.gather([]int64{from, to}, dayNow, store.NeedAll, false, false, nil)
	if err != nil {
		return nil, err
	}
	a := g.parts[0]
	if a.rows == 0 {
		return nil, nil
	}
	r := &store.DayRow{Rows: a.rows, FirstNew: a.firstNew}
	dir := map[uint32]int64{}
	a.dir.each(func(k uint32, n int64) { dir[k] = n })
	r.Block = figures.Block{TS: from, Span: to - from, Old: a.old, ExtraMin: a.minutes, Messages: a.messages,
		PosADSB: a.posADSB, PosMLAT: a.posMLAT, Hist: a.hist, RangeMaxM: a.rangeMax, RangeMaxTS: a.rangeTS,
		DirHist: dir, SingleMsg: a.singleMsg, SinglePos: a.singlePos, Vals: a.vals, Ac: a.ac}
	for i, e := range a.ext {
		if e.n > 0 {
			r.Ext[i] = store.Extreme{Min: e.min, Max: e.max, N: e.n}
		}
	}
	return r, nil
}

// FormHour returns the smallest and largest value of a minute per curve over the minute rows of an
// hour (store.FormHour), as gather finds them.
func FormHour(minutes []*figures.Block) store.HourExtremes {
	var e extremes
	for _, m := range newMinutes(minutes) {
		e.take(unitOf(m))
	}
	var out store.HourExtremes
	for i, x := range e {
		if x.n > 0 {
			out[i] = store.Extreme{Min: x.min, Max: x.max, N: x.n}
		}
	}
	return out
}

// A query takes whole calendar days of the time zone of its range from the rows of qd instead
// of the hours of q60 and q60_ac, as far as they are current (store.DayRows.Until). The result
// is the same as from the hours:
//   - in a zone whose days start on the hour, every whole day inside a part counts, so a part
//     of many days (a week, a year) reads one row per day and only the pieces at its ends by
//     hours;
//   - in a zone with half hours a day is cut out of an hour, which a part of several days
//     counts whole (once in Rows and in the number of hours of a curve) but the rows of qd
//     count in both days; there a part counts only when it is one day, and only when it is old
//     enough for the query to divide its split hours by minutes, as the row does (the minute
//     rows are gone from minLimit on).

// dayCover says for each part of a query which of its days the rows of qd stand in for.
type dayCover struct {
	src   DaySource
	loc   *time.Location
	rows  map[int64]*store.DayRow // by start of the day
	cover [][2]int64              // per part the whole days [from, to) taken from qd; from == to: none
	one   []bool                  // per part: it is exactly one such day
}

func dayStartAt(t int64, loc *time.Location) int64 {
	l := time.Unix(t, 0).In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc).Unix()
}

func nextDayAt(day int64, loc *time.Location) int64 {
	l := time.Unix(day, 0).In(loc)
	return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc).Unix()
}

// readDays reads the rows of qd for the parts and works out which days of them count. nil
// without rows (no zone, no source of days, only short parts, no metrics.db); dbOK says that
// metrics.db was read.
func (q *Q) readDays(bounds []int64, minLimit int64, need store.Need, loc *time.Location) (c *dayCover, dbOK bool, err error) {
	ds, ok := q.Src.(DaySource)
	if !ok || loc == nil {
		return nil, false, nil
	}
	n := len(bounds) - 1
	long := false
	for i := 0; i < n && !long; i++ {
		long = bounds[i+1]-bounds[i] >= 23*figures.Hour
	}
	if !long {
		return nil, false, nil
	}
	need &^= store.NeedAc
	if need&store.NeedDir != 0 { // added up without a map per day
		need = need&^store.NeedDir | store.NeedDirRaw
	}
	dr, ok, err := ds.ReadDays(bounds[0], bounds[n], need)
	if err != nil || !ok {
		return nil, false, err
	}
	until := dr.Until(loc)
	c = &dayCover{src: ds, loc: loc, rows: make(map[int64]*store.DayRow, len(dr.Rows)),
		cover: make([][2]int64, n), one: make([]bool, n)}
	for _, r := range dr.Rows {
		c.rows[r.TS] = r
	}
	for i := 0; i < n; i++ {
		lo, hi := bounds[i], bounds[i+1]
		d := dayStartAt(lo, loc)
		if d < lo {
			d = nextDayAt(d, loc)
		}
		aligned, end, days := mod(d, figures.Hour) == 0, d, 0
		for e := nextDayAt(d, loc); e <= hi && e <= until; e = nextDayAt(e, loc) {
			end, days = e, days+1
			aligned = aligned && mod(e, figures.Hour) == 0
		}
		if days == 0 {
			continue
		}
		one := days == 1 && d == lo && end == hi
		if aligned || one && hi < minLimit {
			c.cover[i], c.one[i] = [2]int64{d, end}, one
		}
	}
	return c, true, nil
}

// hourRanges returns the spans of time of the parts that are still read by hours, adjoining
// ones joined.
func (c *dayCover) hourRanges(bounds []int64) [][2]int64 {
	var out [][2]int64
	add := func(a, b int64) {
		if a >= b {
			return
		}
		if k := len(out); k > 0 && out[k-1][1] == a {
			out[k-1][1] = b
			return
		}
		out = append(out, [2]int64{a, b})
	}
	for i := 0; i < len(bounds)-1; i++ {
		if c == nil || c.cover[i][0] == c.cover[i][1] {
			add(bounds[i], bounds[i+1])
			continue
		}
		add(bounds[i], c.cover[i][0])
		add(c.cover[i][1], bounds[i+1])
	}
	return out
}

// addDays adds the rows of the covered days to the parts. A part that is one day is made
// from its row alone (a neighbour may have divided an hour to it); its distinct aircraft are
// the counts of the row (acc.acN). For a longer part the aircraft of its days come from
// qd_ac, grouped by SQLite.
func (q *Q) addDays(g *gathered, c *dayCover, need store.Need) error {
	if c == nil {
		return nil
	}
	for i, p := range g.parts {
		cv := c.cover[i]
		if cv[0] == cv[1] {
			continue
		}
		if c.one[i] {
			p = newAcc(p.from, p.to)
			p.acRead = need&store.NeedAc != 0
			g.parts[i] = p
		}
		for d := cv[0]; d < cv[1]; d = nextDayAt(d, c.loc) {
			if r := c.rows[d]; r != nil {
				p.day(r)
				// The row is not used for its maps again; let them go before the maps of the
				// part grow, so that a range of years does not hold both at once.
				r.Hist, r.DirRaw = nil, nil
			}
		}
		if need&store.NeedAc == 0 {
			continue
		}
		if c.one[i] {
			p.acN = &[3]int64{}
			if r := c.rows[cv[0]]; r != nil {
				*p.acN = r.AcN
			}
			continue
		}
		list, _, err := c.src.DayAircraft(cv[0], cv[1])
		if err != nil {
			return err
		}
		for _, x := range list {
			a := figures.NewAc()
			a.Grp = x.Grp
			p.addAc(x.Hex, a)
		}
	}
	return nil
}
