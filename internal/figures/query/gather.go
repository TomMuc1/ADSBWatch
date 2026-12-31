package query

import (
	"math"
	"sort"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// acc adds up the stored figures of one part of a query, [from, to).
type acc struct {
	from, to  int64
	rows      int // rows of q60 or q1 that gave figures
	minutes   int64
	messages  int64
	posADSB   int64
	posMLAT   int64
	hist      map[int]int64
	rangeMax  float64 // NaN = none
	rangeTS   int64
	dir       dirSums
	singleMsg int64
	singlePos int64
	vals      [metrics.NumKeys]figures.Val
	ac        map[uint32]*figures.Ac
	old       bool           // holds rows converted from version 1.x
	firstNew  int64          // start of the first row of version 2 in the part, 0 = none
	acRead    bool           // the aircraft were read
	acN       *[3]int64      // distinct aircraft by group of a whole day taken from its row of qd, in place of ac
	ext       extremes       // of the units (minutes or hours) of the part, for the curves
	hold      *figures.Block // the hour of version 1.x a part shorter than an hour lies in (held)
	holdVals  bool           // also its stored values: there are none by minute
}

// dirSums adds up dir_hist: an array for all real distances instead of a map, which a range of
// years would change half a million times.
type dirSums struct {
	near []int64 // by sector and bin
	far  map[uint32]int64
}

const dirNear = 128 // bins of near, 1280 km

func (d *dirSums) add(k uint32, n int64) {
	if s, bin := figures.SplitDirBin(k); s < figures.Sectors && bin < dirNear {
		if d.near == nil {
			d.near = make([]int64, figures.Sectors*dirNear)
		}
		d.near[s*dirNear+bin] += n
		return
	}
	if d.far == nil {
		d.far = map[uint32]int64{}
	}
	d.far[k] += n
}

func (d *dirSums) each(fn func(k uint32, n int64)) {
	for i, n := range d.near {
		if n != 0 {
			fn(figures.DirBin(i/dirNear, i%dirNear), n)
		}
	}
	for k, n := range d.far {
		fn(k, n)
	}
}

func newAcc(from, to int64) *acc {
	return &acc{from: from, to: to, rangeMax: math.NaN(), hist: map[int]int64{},
		ac: map[uint32]*figures.Ac{}}
}

func (a *acc) row(b *figures.Block) {
	a.rows++
	if b.Old {
		a.old = true
	} else if a.firstNew == 0 || b.TS < a.firstNew {
		a.firstNew = b.TS
	}
}

func (a *acc) addRange(m float64, ts int64) {
	if !math.IsNaN(m) && (math.IsNaN(a.rangeMax) || m > a.rangeMax) {
		a.rangeMax, a.rangeTS = m, ts
	}
}

func (a *acc) addAc(hex uint32, x *figures.Ac) {
	if have := a.ac[hex]; have != nil {
		have.Add(x)
		return
	}
	c := *x
	a.ac[hex] = &c
}

// whole adds all of b; the values only if vals.
func (a *acc) whole(b *figures.Block, vals bool) {
	a.row(b)
	a.sums(b, vals)
}

// sums adds the figures of b without counting it as a row.
func (a *acc) sums(b *figures.Block, vals bool) {
	a.minutes += b.Minutes()
	a.messages += b.Messages
	a.posADSB += b.PosADSB
	a.posMLAT += b.PosMLAT
	for k, n := range b.Hist {
		a.hist[k] += n
	}
	a.addRange(b.RangeMaxM, b.RangeMaxTS)
	for k, n := range b.DirHist {
		a.dir.add(k, n)
	}
	a.singleMsg += b.SingleMsg
	a.singlePos += b.SinglePos
	if vals {
		a.addVals(b)
	}
	for h, x := range b.Ac {
		a.addAc(h, x)
	}
}

// day adds a row of qd: all hours of a calendar day (days.go).
func (a *acc) day(r *store.DayRow) {
	a.rows += r.Rows
	a.old = a.old || r.Old
	if r.FirstNew != 0 && (a.firstNew == 0 || r.FirstNew < a.firstNew) {
		a.firstNew = r.FirstNew
	}
	a.sums(&r.Block, true)
	figures.EachDirHist(r.DirRaw, a.dir.add) // what can be read of a damaged one counts
	var e extremes
	for i, x := range r.Ext {
		e[i].min, e[i].max, e[i].n = x.Min, x.Max, x.N
	}
	a.ext.merge(&e)
}

// unit takes in the derived values of one unit of the part (see curves.go).
func (a *acc) unit(v [numDerived]float64) { a.ext.take(v) }

func (a *acc) addVals(b *figures.Block) {
	for i := range a.vals {
		a.vals[i].Add(b.Vals[i])
	}
}

// merge adds the figures of another part (for totals over several parts).
func (a *acc) merge(o *acc) {
	a.rows += o.rows
	a.minutes += o.minutes
	a.messages += o.messages
	a.posADSB += o.posADSB
	a.posMLAT += o.posMLAT
	for k, n := range o.hist {
		a.hist[k] += n
	}
	a.addRange(o.rangeMax, o.rangeTS)
	o.dir.each(a.dir.add)
	a.singleMsg += o.singleMsg
	a.singlePos += o.singlePos
	for i := range a.vals {
		a.vals[i].Add(o.vals[i])
	}
	for h, x := range o.ac {
		a.addAc(h, x)
	}
	a.old = a.old || o.old
	if o.firstNew != 0 && (a.firstNew == 0 || o.firstNew < a.firstNew) {
		a.firstNew = o.firstNew
	}
	a.acRead = a.acRead || o.acRead
	a.ext.merge(&o.ext)
}

// gathered is what gather returns besides the parts.
type gathered struct {
	parts    []*acc
	dbOK     bool
	old      bool  // some part holds converted rows
	firstNew int64 // start of the first row of version 2 in the query, 0 = none
}

// index returns the part containing t, -1 outside all parts.
func index(bounds []int64, t int64) int {
	if t < bounds[0] || t >= bounds[len(bounds)-1] {
		return -1
	}
	return sort.Search(len(bounds), func(i int) bool { return bounds[i] > t }) - 1
}

// gather reads the stored figures and divides them into the parts [bounds[i], bounds[i+1])
// (UTC seconds, ascending) by the rules of SPEC 8:
//   - an hour of q60 inside one part goes to it whole;
//   - a split hour of the last 31 days takes its sums, distances, values and minutes from
//     q1, minute by minute; dir_hist and single_* (not in q1) are divided by its minutes
//     with messages; an aircraft goes to every part its time in the hour touches;
//   - a split hour older than that takes its minutes from min_mask exactly, divides sums and
//     bins by those minutes and gives aircraft, largest distance and values to the part in
//     which the hour starts;
//   - a converted row (old) goes whole to the part in which it starts; an old hour that is
//     split takes its values from the old rows of q1 minute by minute where there are any.
//
// Shares are whole numbers whose pieces add up to the figure of the hour. need says which
// parts of the rows are read (store.Need; NeedAc: the aircraft of q60_ac). minutes says whether
// parts are shorter than an hour. units says whether the units of the curves (minimum and
// maximum, curves.go) are minutes wherever the minute rows are kept; otherwise they are the
// rows of q60. loc is the time zone of the query: with it whole calendar days are taken from
// the rows of qd, where there are any (days.go); nil reads all hours.
func (q *Q) gather(bounds []int64, now int64, need store.Need, minutes, units bool, loc *time.Location) (gathered, error) {
	g := gathered{parts: make([]*acc, len(bounds)-1)}
	for i := range g.parts {
		g.parts[i] = newAcc(bounds[i], bounds[i+1])
		g.parts[i].acRead = need&store.NeedAc != 0
	}
	from, to := bounds[0], bounds[len(bounds)-1]
	if from >= to {
		return g, nil
	}
	// The minute rows exist completely from minLimit on (SPEC 8).
	minLimit := figures.Start(now-int64(figures.KeepMinutes/time.Second), figures.Hour) + figures.Hour
	days, dbOK, err := q.readDays(bounds, minLimit, need, loc)
	if err != nil {
		return g, err
	}
	g.dbOK = dbOK
	var hours []*figures.Block
	for _, r := range days.hourRanges(bounds) {
		bs, ok, err := q.Src.ReadNeeded(figures.Start(r[0], figures.Hour), r[1], figures.Hour, need)
		if err != nil {
			return g, err
		}
		g.dbOK = g.dbOK || ok
		hours = append(hours, bs...)
	}
	split := func(h int64) bool {
		if h < from || h+figures.Hour > to {
			return true
		}
		i := index(bounds, h)
		return bounds[i+1] < h+figures.Hour
	}
	// Hours inside one part need only the extremes of their minutes.
	var kept map[int64]store.HourExtremes
	if src, ok := q.Src.(HourSource); ok && units && !minutes {
		if kept, err = src.ReadHourExtremes(figures.Start(from, figures.Hour), to); err != nil {
			return g, err
		}
	}
	// Which hours need their minute rows, read in runs of neighbouring hours.
	var need60 []int64
	for _, b := range hours {
		if _, ok := kept[b.TS]; ok && !b.Old && b.Span == figures.Hour && !split(b.TS) {
			continue
		}
		if b.Span == figures.Hour && (split(b.TS) && (b.Old || b.TS >= minLimit) || units && !b.Old && b.TS >= minLimit) {
			need60 = append(need60, b.TS)
		}
	}
	mins := map[int64][]*figures.Block{} // by hour
	read := func(f, t int64) error {
		bs, _, err := q.Src.ReadNeeded(f, t, figures.Minute, need&(store.NeedHist|store.NeedVals))
		for _, m := range bs {
			h := figures.Start(m.TS, figures.Hour)
			mins[h] = append(mins[h], m)
		}
		return err
	}
	if (minutes || units) && len(kept) == 0 && len(need60) > 0 {
		if err := read(need60[0], need60[len(need60)-1]+figures.Hour); err != nil {
			return g, err
		}
	} else {
		for i := 0; i < len(need60); {
			j := i
			for j+1 < len(need60) && need60[j+1] == need60[j]+figures.Hour {
				j++
			}
			if err := read(need60[i], need60[j]+figures.Hour); err != nil {
				return g, err
			}
			i = j + 1
		}
	}

	for _, b := range hours {
		switch {
		case b.Old || b.Span != figures.Hour:
			i := index(bounds, b.TS)
			ms := oldMinutes(mins[b.TS])
			if minutes && b.Span == figures.Hour {
				for j := sort.Search(len(g.parts), func(j int) bool { return g.parts[j].to > b.TS }); j < len(g.parts) && g.parts[j].from < b.TS+figures.Hour; j++ {
					g.parts[j].hold, g.parts[j].holdVals = b, len(ms) == 0
				}
			}
			if b.Span == figures.Hour && split(b.TS) && len(ms) > 0 {
				// The values minute by minute, the rest where the hour starts.
				for _, m := range ms {
					if j := index(bounds, m.TS); j >= 0 {
						g.parts[j].addVals(m)
					}
				}
				if i >= 0 {
					g.parts[i].whole(b, false)
					g.parts[i].unit(unitOf(b))
				}
				continue
			}
			if i >= 0 {
				g.parts[i].whole(b, true)
				g.parts[i].unit(unitOf(b))
			}
		case !split(b.TS):
			p := g.parts[index(bounds, b.TS)]
			p.whole(b, true)
			if k, ok := kept[b.TS]; ok && units {
				var e extremes
				for i, x := range k {
					e[i].min, e[i].max, e[i].n = x.Min, x.Max, x.N
				}
				p.ext.merge(&e)
				continue
			}
			ms := newMinutes(mins[b.TS])
			if !units || len(ms) == 0 {
				p.unit(unitOf(b))
			}
			for _, m := range ms {
				p.unit(unitOf(m))
			}
		default:
			g.divide(bounds, b, mins[b.TS], b.TS >= minLimit)
		}
	}
	if err := q.addDays(&g, days, need); err != nil {
		return g, err
	}
	for _, p := range g.parts {
		g.old = g.old || p.old
		if p.firstNew != 0 && (g.firstNew == 0 || p.firstNew < g.firstNew) {
			g.firstNew = p.firstNew
		}
	}
	return g, nil
}

func newMinutes(ms []*figures.Block) []*figures.Block {
	var out []*figures.Block
	for _, m := range ms {
		if !m.Old {
			out = append(out, m)
		}
	}
	return out
}

func oldMinutes(ms []*figures.Block) []*figures.Block {
	var out []*figures.Block
	for _, m := range ms {
		if m.Old {
			out = append(out, m)
		}
	}
	return out
}

// piece is the part of a split hour in one part of the query (i = -1: outside the query).
type piece struct {
	from, to int64
	i        int
	weight   int64 // minutes with messages in the piece
}

// divide shares out a split hour of version 2 (see gather). withMinutes: the minute rows of
// the hour are kept and were read (mins).
func (g *gathered) divide(bounds []int64, b *figures.Block, mins []*figures.Block, withMinutes bool) {
	h := b.TS
	cuts := []int64{h}
	for _, t := range bounds {
		if t > h && t < h+figures.Hour {
			cuts = append(cuts, t)
		}
	}
	cuts = append(cuts, h+figures.Hour)
	ps := make([]piece, len(cuts)-1)
	weights := make([]int64, len(ps))
	sum := int64(0)
	for k := range ps {
		ps[k] = piece{from: cuts[k], to: cuts[k+1], i: index(bounds, cuts[k])}
		for t := ps[k].from; t < ps[k].to; t += figures.Minute {
			if b.Mask.Has(int((t - h) / figures.Minute)) {
				ps[k].weight++
			}
		}
		weights[k] = ps[k].weight
		sum += weights[k]
	}
	if sum == 0 { // no minute with messages: by the length of the pieces
		for k := range ps {
			weights[k] = (ps[k].to - ps[k].from + figures.Minute - 1) / figures.Minute
		}
	}
	share := func(n int64, add func(p *acc, v int64)) {
		if n == 0 {
			return
		}
		for k, v := range allot(n, weights) {
			if ps[k].i >= 0 && v != 0 {
				add(g.parts[ps[k].i], v)
			}
		}
	}
	start := index(bounds, h)
	for _, p := range ps {
		if p.i >= 0 {
			g.parts[p.i].row(b)
		}
	}
	share(b.SingleMsg, func(p *acc, v int64) { p.singleMsg += v })
	share(b.SinglePos, func(p *acc, v int64) { p.singlePos += v })
	for k, n := range b.DirHist {
		k := k
		share(n, func(p *acc, v int64) { p.dir.add(k, v) })
	}

	if withMinutes {
		for _, m := range mins {
			if m.Old {
				continue
			}
			i := index(bounds, m.TS)
			if i < 0 {
				continue
			}
			p := g.parts[i]
			p.minutes += m.Minutes()
			p.messages += m.Messages
			p.posADSB += m.PosADSB
			p.posMLAT += m.PosMLAT
			for k, n := range m.Hist {
				p.hist[k] += n
			}
			p.addRange(m.RangeMaxM, m.RangeMaxTS)
			p.addVals(m)
			p.unit(unitOf(m))
		}
		for hex, a := range b.Ac {
			placed := false
			for _, pc := range ps {
				if pc.i >= 0 && a.Last != 0 && a.First < pc.to && a.Last >= pc.from {
					g.parts[pc.i].addAc(hex, a)
					placed = true
				}
			}
			if !placed && a.Last == 0 && start >= 0 { // time unknown: where the hour starts
				g.parts[start].addAc(hex, a)
			}
		}
		return
	}

	u := unitOf(b)
	for _, pc := range ps {
		if pc.i >= 0 {
			g.parts[pc.i].minutes += pc.weight
			if pc.weight > 0 { // the rates of the hour where it had messages
				g.parts[pc.i].unit(rates(u))
			}
		}
	}
	share(b.Messages, func(p *acc, v int64) { p.messages += v })
	share(b.PosADSB, func(p *acc, v int64) { p.posADSB += v })
	share(b.PosMLAT, func(p *acc, v int64) { p.posMLAT += v })
	for k, n := range b.Hist {
		k := k
		share(n, func(p *acc, v int64) { p.hist[k] += v })
	}
	if start >= 0 {
		p := g.parts[start]
		p.addRange(b.RangeMaxM, b.RangeMaxTS)
		p.addVals(b)
		p.unit(ranges(u))
		for hex, a := range b.Ac {
			p.addAc(hex, a)
		}
	}
}

// allot divides n into whole shares by weights (largest remainder), adding up to n exactly.
func allot(n int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	var total int64
	for _, w := range weights {
		total += w
	}
	if total == 0 {
		return out
	}
	type rest struct {
		k int
		r int64
	}
	rs := make([]rest, len(weights))
	left := n
	for k, w := range weights {
		out[k] = n * w / total
		left -= out[k]
		rs[k] = rest{k, n * w % total}
	}
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].r > rs[j].r })
	for i := 0; left > 0; i = (i + 1) % len(rs) {
		out[rs[i].k]++
		left--
	}
	return out
}
