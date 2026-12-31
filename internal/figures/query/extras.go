package query

import (
	"math"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

const (
	// RefDays is the number of days the comparison band is made of.
	RefDays = 7
	// RecentAge is how far back a value still counts as recent; LastAge how long a finished
	// minute counts as the last one.
	RecentAge = 5 * time.Minute
	LastAge   = 3 * time.Minute
)

// unitValue returns the value of key in one stored minute (derived curves and stored
// values alike); ok is false without one.
func unitValue(b *figures.Block, k metrics.Key) (float64, bool) {
	for i, dk := range derivedKeys {
		if dk == k {
			v := unitOf(b)[i]
			return v, !math.IsNaN(v)
		}
	}
	if k < 0 || int(k) >= metrics.NumKeys {
		return 0, false
	}
	if v := b.Vals[k]; v.N > 0 {
		return v.Sum / float64(v.N), true
	}
	return 0, false
}

func allKeys(keys []metrics.Key) []metrics.Key {
	if keys != nil {
		return keys
	}
	keys = make([]metrics.Key, metrics.NumKeys)
	for k := range keys {
		keys[k] = metrics.Key(k)
	}
	return keys
}

// Live is what the pages show of the last minutes.
type Live struct {
	// Recent holds the keys with a value in the last five minutes (RecentAge, the running
	// minute included), whatever range is shown.
	Recent map[metrics.Key]bool
	// Last holds the values of the last finished minute (Q.Unfinished; without it the newest one that ended at most
	// LastAge ago); LastAt is its start (zero = none).
	Last   map[metrics.Key]float64
	LastAt time.Time
}

// Live returns Recent and Last for keys (nil = all) from the minute rows.
func (q *Q) Live(keys []metrics.Key) (Live, error) {
	out := Live{Recent: map[metrics.Key]bool{}, Last: map[metrics.Key]float64{}}
	now := q.now().Unix()
	cur := figures.Start(now, figures.Minute)
	from := cur - int64(RecentAge/time.Second) + figures.Minute
	unfinished, oldest := cur, now-int64(LastAge/time.Second)-figures.Minute
	if q.Unfinished != nil { // asked before reading: a row completed meanwhile does no harm
		if ts := q.Unfinished(); ts != 0 {
			unfinished = min(cur, ts)
			oldest = unfinished - figures.Minute // after a gap in the reception the minute before it is not the last one
		}
	}
	keys = allKeys(keys)
	need := store.NeedVals
	if hasKey(keys, metrics.RangeMed) {
		need |= store.NeedHist // the median range
	}
	bs, _, err := q.Src.ReadNeeded(from, cur+figures.Minute, figures.Minute, need)
	if err != nil {
		return out, err
	}
	var newest *figures.Block
	for _, b := range bs {
		if b.Old {
			continue
		}
		for _, k := range keys {
			if _, ok := unitValue(b, k); ok {
				out.Recent[k] = true
			}
		}
		if b.TS < unfinished && b.TS >= oldest && (newest == nil || b.TS > newest.TS) {
			newest = b
		}
	}
	if newest != nil {
		out.LastAt = time.Unix(newest.TS, 0).UTC()
		for _, k := range keys {
			if v, ok := unitValue(newest, k); ok {
				out.Last[k] = v
			}
		}
	}
	return out, nil
}

// Reference returns for every step of r (as Series gives them) the values of key in the same
// step on each of the last RefDays days (fixed 24 hours back): mean of the means, smallest
// minimum and largest maximum; N = 0 where no day has a value. Meant for steps of at most an
// hour dividing a day. The rows of the seven days are read once, neighbouring days in one go.
func (q *Q) Reference(r Range, step Step, key metrics.Key) ([]Value, error) {
	now := q.now()
	r, ok := r.clip(now)
	if !ok || step < 0 || time.Duration(step) < time.Minute {
		return nil, nil
	}
	starts := stepBounds(r.From, r.To, step, r.loc())
	starts = starts[:len(starts)-1]
	type cell struct {
		sum      float64
		n        int
		min, max float64
	}
	cells := make([]cell, len(starts))
	pos := map[int64]int{}
	for i, t := range starts {
		pos[t] = i
	}
	// The rows the days read: from the hour of the first step to the end of the hour of the
	// last; days less than an hour apart are read as one span.
	var spans [][2]int64
	for d := int64(RefDays); d >= 1; d-- {
		shift := time.Duration(d) * 24 * time.Hour
		b := stepBounds(r.From.Add(-shift), r.To.Add(-shift), step, r.loc())
		s := [2]int64{figures.Start(b[0], figures.Hour), figures.Start(b[len(b)-1]-1, figures.Hour) + figures.Hour}
		if k := len(spans) - 1; k >= 0 && s[0]-spans[k][1] <= figures.Hour {
			spans[k][1] = s[1]
			continue
		}
		spans = append(spans, s)
	}
	add := func(i int, v Value) {
		c := &cells[i]
		if c.n == 0 || v.Min < c.min {
			c.min = v.Min
		}
		if c.n == 0 || v.Max > c.max {
			c.max = v.Max
		}
		c.sum += v.Mean
		c.n++
	}
	result := func() []Value {
		out := make([]Value, len(cells))
		for i, c := range cells {
			if c.n > 0 {
				out[i] = Value{Mean: c.sum / float64(c.n), Min: c.min, Max: c.max, N: int64(c.n)}
			}
		}
		return out
	}
	if done, err := q.referenceSums(r, step, key, now, starts[0], len(starts), add); err != nil {
		return nil, err
	} else if done {
		return result(), nil
	}
	want := Want{Keys: []metrics.Key{key}}
	ahead, err := newReadAhead(q.Src, spans, want.need(), time.Duration(step) < 24*time.Hour)
	if err != nil {
		return nil, err
	}
	day := &Q{Src: ahead, Passes: q.Passes, Now: func() time.Time { return now }}
	for d := int64(1); d <= RefDays; d++ {
		shift := time.Duration(d) * 24 * time.Hour
		s, err := day.Series(Range{From: r.From.Add(-shift), To: r.To.Add(-shift), Loc: r.Loc}, step, want)
		if err != nil {
			return nil, err
		}
		for _, p := range s.Points {
			i, ok := pos[p.From.Add(shift).Unix()]
			v := p.Shown(key)
			if ok && v.N != 0 {
				add(i, v)
			}
		}
	}
	return result(), nil
}

// referenceSums is Reference for a rate made of one sum of the minute rows (messages, positions):
// the values series gives for steps shorter than an hour, whose sums and extremes come from the
// minutes alone. done is false where it does not apply; then nothing was added.
func (q *Q) referenceSums(r Range, step Step, key metrics.Key, now time.Time, first int64, n int, add func(i int, v Value)) (done bool, err error) {
	src, ok := q.Src.(SumSource)
	s := int64(time.Duration(step) / time.Second)
	if !ok || s >= figures.Hour || figures.Hour%s != 0 {
		return false, nil
	}
	const day = 24 * figures.Hour
	if first-RefDays*day < figures.Start(now.Unix()-int64(figures.KeepMinutes/time.Second), figures.Hour)+figures.Hour {
		return false, nil // the minute rows are not all there any more
	}
	days := make([][]store.MinuteSum, RefDays+1)
	for d := int64(1); d <= RefDays; d++ {
		var ok bool
		if days[d], ok, err = src.MinuteSums(first-d*day, r.To.Unix()-d*day, key); err != nil || !ok {
			return false, err
		}
	}
	for d := int64(1); d <= RefDays; d++ {
		from := first - d*day
		for ms := days[d]; len(ms) > 0; {
			i := int((ms[0].TS - from) / s)
			var sum, minutes int64
			var v Value
			for ; len(ms) > 0 && int((ms[0].TS-from)/s) == i; ms = ms[1:] {
				sum += ms[0].Sum
				if ms[0].Minutes == 0 {
					continue
				}
				minutes += ms[0].Minutes
				x := float64(ms[0].Sum) / float64(ms[0].Minutes*60)
				if v.N == 0 || x < v.Min {
					v.Min = x
				}
				if v.N == 0 || x > v.Max {
					v.Max = x
				}
				v.N++
			}
			if v.N > 0 && i < n {
				v.Mean = float64(sum) / float64(minutes*60)
				v.Min, v.Max = math.Min(v.Min, v.Mean), math.Max(v.Max, v.Mean)
				add(i, v)
			}
		}
	}
	return true, nil
}

// Dirs are the ranges per direction over a span (Figures.DirMaxM and DirMedM, 0 = none).
type Dirs struct {
	Head
	MaxM, MedM [figures.Sectors]float64
}

// Directions returns the farthest and the median distance per direction over r. Converted
// rows of version 1.x lack them (Head.PartialSince says from when they are there).
// For a long range the result may be up to CacheAge old (see LongSpan).
func (q *Q) Directions(r Range) (Dirs, error) {
	now := q.now()
	r, ok := r.clip(now)
	if !ok {
		return Dirs{}, nil
	}
	return cached(q, "directions", r.From.Unix(), r, now, func() (Dirs, error) { return q.directions(r, now) })
}

func (q *Q) directions(r Range, now time.Time) (Dirs, error) {
	var out Dirs
	g, err := q.gather([]int64{r.From.Unix(), r.To.Unix()}, now.Unix(), store.NeedDir, false, false, r.loc())
	if err != nil {
		return out, err
	}
	var cs int64
	if out.Head, cs, err = q.head(r, g); err != nil {
		return out, err
	}
	f := figuresOf(g.parts[0], startedAt(cs, now.Unix()), []metrics.Key{})
	out.MaxM, out.MedM = f.DirMaxM, f.DirMedM
	return out, nil
}
