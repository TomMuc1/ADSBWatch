// Package query is the only reader of the stored figures of version 2 (SPEC 8): it
// adds up q60, q60_ac and q1 for any span of time and time zone and returns finished
// figures; pages and mails only format them. Times are UTC seconds inside and time.Time
// outside.
package query

import (
	"math"
	"sort"
	"sync"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// Source reads the stored figures without ever writing (store.Writer). ReadNeeded reads
// only the parts named by need (store.Need); the others stay empty.
type Source interface {
	ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error)
	CountStart() (int64, error)
}

// DaySource is a Source that also holds the rows per calendar day (store.Writer); the
// queries use them for whole days (days.go). A Source without them is read by hours only.
type DaySource interface {
	ReadDays(from, to int64, need store.Need) (store.DayRows, bool, error)
	DayAircraft(from, to int64) ([]store.DayAc, bool, error)
}

// HourSource is a Source that keeps the extremes of the minutes per hour (store.Writer; see
// store.HourExtremes).
type HourSource interface {
	ReadHourExtremes(from, to int64) (map[int64]store.HourExtremes, error)
}

// SumSource is a Source that can read one sum of the minute rows by itself, which is far faster
// (store.Writer; see store.DB.MinuteSums).
type SumSource interface {
	MinuteSums(from, to int64, key metrics.Key) ([]store.MinuteSum, bool, error)
}

// Passes reads the figures of the passes and alarms (store.Writer).
type Passes interface {
	Figures(from, to time.Time) (store.Figures, error)
}

// Q answers the queries. Now is the clock of the service (receiver time, SPEC 3).
type Q struct {
	Src    Source
	Passes Passes
	Now    func() time.Time
	// Unfinished returns the start of the first minute whose stored row is not complete yet (0 = not known); nil =
	// the running one. The receiver ends the minutes, so a row can lag behind the clock.
	Unfinished func() int64

	long     sync.Mutex // one long query at a time (cache.go)
	cacheMu  sync.Mutex // guards cache and cacheGen
	cache    map[string]cacheEntry
	cacheGen uint64
}

// Range is the half-open span [From, To) in the time zone Loc (nil = UTC), which sets the
// calendar days and weeks. Times after now are left out.
type Range struct {
	From, To time.Time
	Loc      *time.Location
}

func (r Range) loc() *time.Location {
	if r.Loc == nil {
		return time.UTC
	}
	return r.Loc
}

// NumBands is the number of distance bands of the ADS-B positions (0–80, 80–160 … from
// 400 km); BandWidthM is their width.
const (
	NumBands   = 6
	BandWidthM = 80000
)

// Aircraft are distinct aircraft by their best kind of position; Pct are the shares in
// whole per cent of ADSB, MLAT and NoPos, adding up to 100 (all 0 without aircraft).
type Aircraft struct {
	ADSB, MLAT, NoPos, Total int
	Pct                      [3]int
}

// Value is one measured value over a span; N = 0: none.
type Value struct {
	Mean, Min, Max float64
	N              int64
}

// Figures are the reception figures of one span.
type Figures struct {
	From, To   time.Time
	Rows       int   // stored rows that gave figures; 0 = nothing recorded
	Minutes    int64 // whole minutes with messages
	Expected   int64 // whole minutes counted: from the start of counting until now
	sending    int64 // minutes with messages, also partly counted ones, for the rates
	Missing    int64 // Expected - Minutes, at least 0
	Messages   int64
	PosADSB    int64
	PosMLAT    int64
	PosNoDist  int64 // ADS-B positions without a checked distance
	Aircraft   Aircraft
	RangeMaxM  float64   // 0 = none
	RangeMaxAt time.Time // zero = none; for converted days the start of the day
	Bands      [NumBands]int64
	BandPct    [NumBands]int // shares of Bands in whole per cent, adding up to 100
	Vals       [metrics.NumKeys]Value
	New        int  // Reception.Days only: aircraft heard for the first time in the range on this day
	Cut        bool // Reception.Days only: the first day of the range, which starts after midnight

	// Farthest and median distance per direction, 0 = none. Rows of version 1.x lack them:
	// they are those of version 2 in the span, see PartialSince of the result.
	DirMaxM [figures.Sectors]float64 // farthest 10 km bin with positions per direction (upper edge), 0 = none
	DirMedM [figures.Sectors]float64 // median distance of the positions per direction, 0 = none

	// RangeMedM is the median of the checked distances, 0 = none, also with converted rows of version 1.x in the span
	// (SPEC 8); see PartialSince of the result.
	RangeMedM float64

	// held are, in a step of Series shorter than an hour, the values of the hour of version 1.x
	// around it. They are for drawing only (Shown) and part of no sum or mean.
	held map[metrics.Key]Value
}

// Shown is the value a curve draws for k: that of the step, or where version 1.x kept only one
// for the whole hour, that one in each of its steps. Only Vals may be added up.
func (f Figures) Shown(k metrics.Key) Value {
	if v, ok := f.held[k]; ok {
		return v
	}
	return f.Vals[k]
}

// AvailPct is the availability in per cent, the one rounding of all pages and mails
// (SPEC 8, AUDIT 7.2): minutes with messages ÷ minutes counted, cut (not rounded) to 0.1;
// 100.0 only without a missing minute. 0 when nothing was counted.
func (f Figures) AvailPct() float64 {
	if f.Expected <= 0 {
		return 0
	}
	if f.Minutes >= f.Expected {
		return 100
	}
	p := math.Floor(float64(f.Minutes)/float64(f.Expected)*1000) / 10
	return math.Min(p, 99.9)
}

// MsgsPerSec is the mean message rate over the minutes with messages.
func (f Figures) MsgsPerSec() float64 {
	if f.sending == 0 {
		return 0
	}
	return float64(f.Messages) / float64(f.sending*60)
}

// Head is what every result says about the data behind it.
type Head struct {
	CountStart time.Time // start of counting; zero = unknown
	// Partial: counting began after the start of the range; figures only from CountStart.
	Partial bool
	// PartialSince is set when the range holds converted rows of version 1.x: the figures
	// they lack (see Figures.RangeMedM) are only there from this time on (the first row of
	// version 2); zero with converted rows only.
	PartialSince time.Time
	Old          bool // the range holds converted rows
	DBOK         bool // metrics.db was readable; otherwise only what waits for the next write
}

// readable is DBOK, for cached.
func (h Head) readable() bool { return h.DBOK }

func (q *Q) now() time.Time {
	if q.Now == nil {
		return time.Now()
	}
	return q.Now()
}

// started is where the counting began and stands. The minute in which it began and the running one are only
// partly counted: they do not count for the availability, neither as received nor as missing.
type started struct {
	cs, now     int64 // start of counting (0 = unknown) and now, UTC seconds
	first, last int64 // start of these minutes; first is -1 if counting began with a whole one
	hasFirst    bool  // whether they have messages
	hasLast     bool
}

// startedAt is started without looking at the two minutes: for what does not show the availability.
func startedAt(cs, now int64) started {
	return started{cs: cs, now: now, first: -1, last: figures.Start(now, figures.Minute)}
}

func (q *Q) started(cs, now int64) (started, error) {
	s := startedAt(cs, now)
	has := func(minute int64) (bool, error) {
		h := figures.Start(minute, figures.Hour)
		bs, _, err := q.Src.ReadNeeded(h, h+1, figures.Hour, 0)
		if err != nil || len(bs) == 0 || bs[0].Old || bs[0].Span != figures.Hour {
			return false, err
		}
		return bs[0].Mask.Has(int((minute - h) / figures.Minute)), nil
	}
	var err error
	if s.hasLast, err = has(s.last); err != nil {
		return s, err
	}
	if cs != 0 && cs%figures.Minute != 0 {
		s.first = figures.Start(cs, figures.Minute)
		s.hasFirst, err = has(s.first)
	}
	return s, err
}

// avail returns the whole minutes counted in [from, to) and those of the minutes with messages that are among
// them.
func (s started) avail(from, to, minutes int64) (received, expected int64) {
	in := func(m int64) bool { return m >= from && m < to }
	if in(s.last) && s.hasLast {
		minutes--
	}
	if in(s.first) && s.hasFirst && s.first != s.last {
		minutes--
	}
	if s.first >= from {
		from = s.first + figures.Minute
	} else if s.cs > from {
		from = s.cs
	}
	if s.last < to {
		to = s.last
	}
	if to > from {
		expected = (to - from) / figures.Minute
	}
	return minutes, expected
}

// head fills Head and returns the start of counting.
func (q *Q) head(r Range, g gathered) (Head, int64, error) {
	h := Head{DBOK: g.dbOK, Old: g.old}
	cs, err := q.Src.CountStart()
	if err != nil {
		return h, 0, err
	}
	if cs != 0 {
		h.CountStart = time.Unix(cs, 0).UTC()
		h.Partial = cs > r.From.Unix()
	}
	if g.old && g.firstNew != 0 {
		h.PartialSince = time.Unix(g.firstNew, 0).UTC()
	}
	return h, cs, nil
}

// figuresOf turns a part into Figures.
func figuresOf(a *acc, s started, keys []metrics.Key) Figures {
	f := Figures{From: time.Unix(a.from, 0).UTC(), To: time.Unix(a.to, 0).UTC(), Rows: a.rows,
		sending: a.minutes, Messages: a.messages, PosADSB: a.posADSB, PosMLAT: a.posMLAT}
	f.Minutes, f.Expected = s.avail(a.from, a.to, a.minutes)
	if f.Missing = f.Expected - f.Minutes; f.Missing < 0 {
		f.Missing = 0
	}
	var withDist int64
	for bin, n := range a.hist {
		withDist += n
		b := bin * figures.BinM / BandWidthM
		if b >= NumBands {
			b = NumBands - 1
		}
		f.Bands[b] += n
	}
	if f.PosNoDist = a.posADSB - withDist; f.PosNoDist < 0 {
		f.PosNoDist = 0
	}
	f.BandPct = pct6(f.Bands)
	if !math.IsNaN(a.rangeMax) {
		f.RangeMaxM, f.RangeMaxAt = a.rangeMax, time.Unix(a.rangeTS, 0).UTC()
	}
	var grp [3]int64
	if a.acN != nil {
		grp = *a.acN
	}
	for _, x := range a.ac {
		if x.Grp <= figures.ADSB {
			grp[x.Grp]++
		}
	}
	f.Aircraft = Aircraft{ADSB: int(grp[figures.ADSB]), MLAT: int(grp[figures.MLAT]), NoPos: int(grp[figures.NoPos]),
		Total: int(grp[0] + grp[1] + grp[2])}
	p := percent([]int64{grp[figures.ADSB], grp[figures.MLAT], grp[figures.NoPos]})
	copy(f.Aircraft.Pct[:], p)
	fill := func(k int) {
		if v := a.vals[k]; v.N > 0 {
			f.Vals[k] = Value{Mean: v.Sum / float64(v.N), Min: float64(v.Min), Max: float64(v.Max), N: v.N}
		}
	}
	if keys == nil {
		for k := range a.vals {
			fill(k)
		}
	} else {
		for _, k := range keys {
			if k >= 0 && int(k) < metrics.NumKeys {
				fill(int(k))
			}
		}
	}
	fillDerived(&f, a, func(k metrics.Key) bool {
		if keys == nil {
			return true
		}
		for _, x := range keys {
			if x == k {
				return true
			}
		}
		return false
	})
	var bySector [figures.Sectors]map[int]int64
	a.dir.each(func(k uint32, n int64) {
		s, bin := figures.SplitDirBin(k)
		if s >= figures.Sectors || n <= 0 {
			return
		}
		if m := float64((bin + 1) * figures.DirBinM); m > f.DirMaxM[s] {
			f.DirMaxM[s] = m
		}
		if bySector[s] == nil {
			bySector[s] = map[int]int64{}
		}
		bySector[s][bin] = n
	})
	for s, h := range bySector {
		f.DirMedM[s] = medianBins(h, figures.DirBinM)
	}
	if !a.old {
		f.RangeMedM = median(a.hist)
	}
	return f
}

// median returns the median distance of the bins of hist (m), linear within its bin.
func median(hist map[int]int64) float64 { return medianBins(hist, figures.BinM) }

// medianBins is median for bins of the width width (m).
func medianBins(hist map[int]int64, width int) float64 {
	if m, ok := medianDense(hist, width); ok {
		return m
	}
	var total int64
	bins := make([]int, 0, len(hist))
	for b, n := range hist {
		if n > 0 {
			bins = append(bins, b)
			total += n
		}
	}
	if total == 0 {
		return 0
	}
	sort.Ints(bins)
	half := float64(total) / 2
	var cum float64
	for _, b := range bins {
		n := float64(hist[b])
		if cum+n >= half {
			return float64(b*width) + float64(width)*(half-cum)/n
		}
		cum += n
	}
	return float64((bins[len(bins)-1] + 1) * width)
}

// medianDense is medianBins for low bins (all real distances), without sorting them.
func medianDense(hist map[int]int64, width int) (float64, bool) {
	var dense [256]int64
	var total int64
	for b, n := range hist {
		if b < 0 || b >= len(dense) {
			return 0, false
		}
		if n > 0 {
			dense[b] = n
			total += n
		}
	}
	if total == 0 {
		return 0, true
	}
	half := float64(total) / 2
	var cum float64
	for b, n := range &dense {
		if n == 0 {
			continue
		}
		if cum+float64(n) >= half {
			return float64(b*width) + float64(width)*(half-cum)/float64(n), true
		}
		cum += float64(n)
	}
	return 0, false
}

// percent returns the shares of v in whole per cent, adding up to 100 (all 0 for an empty v).
func percent(v []int64) []int {
	out := make([]int, len(v))
	var total int64
	for _, x := range v {
		total += x
	}
	if total == 0 {
		return out
	}
	for i, x := range allot(100, v) {
		out[i] = int(x)
	}
	return out
}

func pct6(v [NumBands]int64) (out [NumBands]int) {
	copy(out[:], percent(v[:]))
	return out
}
