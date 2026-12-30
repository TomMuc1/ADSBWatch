package query

import (
	"strconv"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// Reception is the result of Q.Reception.
type Reception struct {
	Head
	Total Figures   // the whole range; sums are those of Days, aircraft distinct over the range
	Days  []Figures // calendar days of the zone in the range, cut to it, oldest first
	// Avg are means per day over the whole days of the range from the start of counting on
	// (a day with the service off counts 0; the cut first day, the running day and days
	// before counting do not); AvgDays is their number.
	AvgDays int
	Avg     struct{ Messages, Aircraft, PosADSB, PosMLAT float64 }
}

// dayBounds returns From, the starts of the calendar days after it and To (UTC seconds).
func dayBounds(from, to time.Time, loc *time.Location) []int64 {
	b := []int64{from.Unix()}
	l := from.In(loc)
	for d := time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		b = append(b, d.Unix())
	}
	return append(b, to.Unix())
}

// clip cuts r to now; ok is false for an empty range.
func (r Range) clip(now time.Time) (Range, bool) {
	if r.To.After(now) {
		r.To = now
	}
	return r, r.From.Before(r.To)
}

// Reception returns the reception figures of r, as a whole and per calendar day, without the
// directions and the sightings of one message or position (DirMaxM, DirMedM, SingleMsg and
// SinglePos stay empty; Directions reads the directions). For a long
// range the result may be up to CacheAge old (see LongSpan); it is shared and must not be changed.
func (q *Q) Reception(r Range) (Reception, error) {
	now := q.now()
	r, ok := r.clip(now)
	if !ok {
		return Reception{}, nil
	}
	return cached(q, "reception", r.From.Unix(), r, now, func() (Reception, error) { return q.reception(r, now) })
}

func (q *Q) reception(r Range, now time.Time) (Reception, error) {
	var out Reception
	g, err := q.gather(dayBounds(r.From, r.To, r.loc()), now.Unix(), store.NeedAll&^store.NeedDir, false, false, r.loc())
	if err != nil {
		return out, err
	}
	var cs int64
	if out.Head, cs, err = q.head(r, g); err != nil {
		return out, err
	}
	st, err := q.started(cs, now.Unix())
	if err != nil {
		return out, err
	}
	total := newAcc(r.From.Unix(), r.To.Unix())
	total.acRead = true
	loc := r.loc()
	news, seen, err := q.newAircraft(g.parts)
	if err != nil {
		return out, err
	}
	var avg []Figures
	for i, p := range g.parts {
		total.merge(p)
		f := figuresOf(p, st, nil)
		f.New = news[i]
		from := time.Unix(p.from, 0).In(loc)
		midnight := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
		f.Cut = i == 0 && !from.Equal(midnight)
		if st.cs > p.from && st.cs < p.to { // counting began on this day
			f.Cut, f.From = true, time.Unix(st.cs, 0).UTC()
		}
		out.Days = append(out.Days, f)
		whole := from.Equal(midnight) && p.to == midnight.AddDate(0, 0, 1).Unix() && p.to <= now.Unix()
		if whole && (st.cs == 0 && f.Rows > 0 || st.cs != 0 && p.from >= st.cs) {
			avg = append(avg, f)
		}
	}
	total.ac, total.acN = nil, &[3]int64{}
	for _, grp := range seen {
		if grp <= figures.ADSB {
			total.acN[grp]++
		}
	}
	out.Total = figuresOf(total, st, nil)
	// Expected is the sum of the days (each from the start of counting on).
	out.Total.Expected = 0
	for _, d := range out.Days {
		out.Total.Expected += d.Expected
	}
	if out.Total.Missing = out.Total.Expected - out.Total.Minutes; out.Total.Missing < 0 {
		out.Total.Missing = 0
	}
	for _, d := range avg {
		out.Avg.Messages += float64(d.Messages)
		out.Avg.Aircraft += float64(d.Aircraft.Total)
		out.Avg.PosADSB += float64(d.PosADSB)
		out.Avg.PosMLAT += float64(d.PosMLAT)
	}
	if n := float64(len(avg)); n > 0 {
		out.AvgDays = len(avg)
		out.Avg.Messages /= n
		out.Avg.Aircraft /= n
		out.Avg.PosADSB /= n
		out.Avg.PosMLAT /= n
	}
	return out, nil
}

// newAircraft returns for each day (part) the number of aircraft heard in it for the first
// time in the range, and the best group of every aircraft of the range. The parts made from
// the rows of qd have no aircraft of their own: a run of them is grouped by SQLite
// (store.DayAc) and gives each aircraft to the first day it was heard on.
func (q *Q) newAircraft(parts []*acc) ([]int, map[uint32]figures.Group, error) {
	news := make([]int, len(parts))
	seen := map[uint32]figures.Group{}
	hear := func(hex uint32, grp figures.Group) bool {
		old, ok := seen[hex]
		if !ok || grp > old {
			seen[hex] = grp
		}
		return !ok
	}
	for i := 0; i < len(parts); {
		if parts[i].acN == nil {
			for hex, x := range parts[i].ac {
				if hear(hex, x.Grp) {
					news[i]++
				}
			}
			i++
			continue
		}
		j := i
		for j+1 < len(parts) && parts[j+1].acN != nil {
			j++
		}
		list, _, err := q.Src.(DaySource).DayAircraft(parts[i].from, parts[j].to)
		if err != nil {
			return nil, nil, err
		}
		at := make(map[int64]int, j-i+1)
		for k := i; k <= j; k++ {
			at[parts[k].from] = k
		}
		for _, x := range list {
			if hear(x.Hex, x.Grp) {
				news[at[x.First]]++
			}
		}
		i = j + 1
	}
	return news, seen, nil
}

// Step is the length of a step of Series; StepDay and StepWeek are calendar days and weeks
// (Monday to Sunday) of the zone of the range.
type Step time.Duration

const (
	StepDay  Step = -1
	StepWeek Step = -2
)

// Want says what Series returns per step: the measured values of Keys (nil = all) and,
// if Aircraft, the distinct aircraft (reads q60_ac, by far the largest table). With Keys only
// Vals is complete: the figures from the distances (Bands, BandPct, PosNoDist, RangeMedM) are
// only there when Keys needs them.
type Want struct {
	Keys     []metrics.Key
	Aircraft bool
}

// need returns the parts of the rows the values are made of. The curves from the sums and the
// largest range need none of them.
func (w Want) need() store.Need {
	var n store.Need
	if w.Keys == nil {
		n = store.NeedHist | store.NeedVals
	}
	for _, k := range w.Keys {
		switch k {
		case metrics.Msgs, metrics.PosADSB, metrics.PosMLAT, metrics.RangeMax:
		case metrics.RangeMed:
			n |= store.NeedHist
		default: // the stored values, among them the aircraft of the messages per aircraft
			n |= store.NeedVals
		}
	}
	if w.Aircraft {
		n |= store.NeedAc
	}
	return n
}

// Series is the result of Q.Series.
type Series struct {
	Head
	Points []Figures // one per step; the first starts at the start of the step containing From
}

// stepBounds returns the starts of the steps from the one containing from on, and to.
func stepBounds(from, to time.Time, step Step, loc *time.Location) []int64 {
	var b []int64
	switch step {
	case StepDay, StepWeek:
		l := from.In(loc)
		d := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
		n := 1
		if step == StepWeek {
			d = d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
			n = 7
		}
		for ; d.Before(to); d = d.AddDate(0, 0, n) {
			b = append(b, d.Unix())
		}
	default:
		s := int64(time.Duration(step) / time.Second)
		for t := from.Unix() - mod(from.Unix(), s); t < to.Unix(); t += s {
			b = append(b, t)
		}
	}
	return append(b, to.Unix())
}

func hasKey(keys []metrics.Key, k metrics.Key) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

// Series returns the figures of r step by step (curves). Sums are exact where steps split
// hours of the last 31 days (minute rows, SPEC 8); Vals holds the stored values and
// the derived curves (curves.go) with their mean, minimum and maximum. For a long range the
// result may be up to CacheAge old (see LongSpan); it is shared and must not be changed.
func (q *Q) Series(r Range, step Step, want Want) (Series, error) {
	now := q.now()
	r, ok := r.clip(now)
	if !ok || (step >= 0 && time.Duration(step) < time.Minute) {
		return Series{}, nil
	}
	bounds := stepBounds(r.From, r.To, step, r.loc())
	key := "series|" + strconv.Itoa(int(step)) + "|" + keysKey(want.Keys) + "|" + strconv.FormatBool(want.Aircraft)
	return cached(q, key, bounds[0], r, now, func() (Series, error) { return q.series(r, bounds, step, want, now) })
}

func (q *Q) series(r Range, bounds []int64, step Step, want Want, now time.Time) (Series, error) {
	var out Series
	short := step >= 0 && time.Duration(step) < time.Hour
	// Minimum and maximum of the curves over minutes for steps shorter than a day, so that
	// a step of an hour still shows its spread; days and weeks over hours (curves.go).
	units := step >= 0 && time.Duration(step) < 24*time.Hour
	g, err := q.gather(bounds, now.Unix(), want.need(), short, units, r.loc())
	if err != nil {
		return out, err
	}
	var cs int64
	if out.Head, cs, err = q.head(r, g); err != nil {
		return out, err
	}
	st := startedAt(cs, now.Unix())
	keys := want.Keys
	if keys == nil {
		keys = []metrics.Key{}
		for k := 0; k < metrics.NumKeys; k++ {
			keys = append(keys, metrics.Key(k))
		}
	}
	for _, p := range g.parts {
		out.Points = append(out.Points, figuresOf(p, st, keys))
	}
	return out, nil
}
