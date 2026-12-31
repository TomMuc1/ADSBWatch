package query

import (
	"math"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// The curves computed from the stored sums instead of stored values (SPEC 8). Figures
// carries them in Vals under their keys, like the stored values:
//   - rates (messages, ADS-B and MLAT positions per second): mean = sum ÷ seconds with
//     messages (minutes with messages × 60);
//   - messages per aircraft (per second): the message rate ÷ the mean number of aircraft
//     heard, so that the curve is the quotient of the two curves (AUDIT F7);
//   - largest range: the largest checked distance of the step, also as mean;
//   - median range: the true median of the checked distances of the step (AUDIT 7.3), not
//     in spans with converted rows of version 1.x.
//
// Min and Max are the smallest and largest value of a unit within the step: of a minute
// where the step is made of minute rows, else of an hour (or of a converted day). A step
// without a minute with messages has no rate (a gap); without a checked distance no range.
const (
	dMsgs = iota
	dPosADSB
	dPosMLAT
	dPerAc
	dRangeMax
	dRangeMed
	numDerived
)

var derivedKeys = [numDerived]metrics.Key{metrics.Msgs, metrics.PosADSB, metrics.PosMLAT, metrics.MsgsPerAc,
	metrics.RangeMax, metrics.RangeMed}

// extremes are the smallest and largest value of the units of a step per derived curve.
type extremes [numDerived]struct {
	min, max float64
	n        int64
}

func (e *extremes) take(v [numDerived]float64) {
	for i, x := range v {
		if math.IsNaN(x) {
			continue
		}
		if e[i].n == 0 || x < e[i].min {
			e[i].min = x
		}
		if e[i].n == 0 || x > e[i].max {
			e[i].max = x
		}
		e[i].n++
	}
}

func (e *extremes) merge(o *extremes) {
	for i, x := range o {
		if x.n == 0 {
			continue
		}
		if e[i].n == 0 || x.min < e[i].min {
			e[i].min = x.min
		}
		if e[i].n == 0 || x.max > e[i].max {
			e[i].max = x.max
		}
		e[i].n += x.n
	}
}

func noDerived() (v [numDerived]float64) {
	for i := range v {
		v[i] = math.NaN()
	}
	return v
}

// derivedOf returns the derived values of sums; NaN = none.
func derivedOf(minutes, messages, posADSB, posMLAT int64, ac figures.Val, rangeMax float64, hist map[int]int64, old bool) [numDerived]float64 {
	v := noDerived()
	if s := float64(minutes * 60); s > 0 {
		v[dMsgs] = float64(messages) / s
		v[dPosADSB] = float64(posADSB) / s
		v[dPosMLAT] = float64(posMLAT) / s
		if ac.N > 0 && ac.Sum > 0 {
			v[dPerAc] = v[dMsgs] / (ac.Sum / float64(ac.N))
		}
	}
	if !math.IsNaN(rangeMax) {
		v[dRangeMax] = rangeMax
	}
	if !old && len(hist) > 0 {
		if m := median(hist); m > 0 {
			v[dRangeMed] = m
		}
	}
	return v
}

// unitOf returns the derived values of one stored row as a unit of a step.
func unitOf(b *figures.Block) [numDerived]float64 {
	return derivedOf(b.Minutes(), b.Messages, b.PosADSB, b.PosMLAT, b.Vals[metrics.Aircraft], b.RangeMaxM, b.Hist, b.Old)
}

// rates keeps only the rates of v, ranges only the distances.
func rates(v [numDerived]float64) [numDerived]float64 {
	v[dRangeMax], v[dRangeMed] = math.NaN(), math.NaN()
	return v
}

func ranges(v [numDerived]float64) [numDerived]float64 {
	for _, i := range []int{dMsgs, dPosADSB, dPosMLAT, dPerAc} {
		v[i] = math.NaN()
	}
	return v
}

// fillDerived sets the derived curves of a part in f.Vals for the keys wanted (nil = all).
func fillDerived(f *Figures, a *acc, want func(metrics.Key) bool) {
	v := derivedOf(a.minutes, a.messages, a.posADSB, a.posMLAT, a.vals[metrics.Aircraft], a.rangeMax, a.hist, a.old)
	if !math.IsNaN(v[dRangeMax]) && a.ext[dRangeMax].n > 0 {
		v[dRangeMax] = math.Max(v[dRangeMax], a.ext[dRangeMax].max)
	}
	for i, k := range derivedKeys {
		f.Vals[k] = Value{}
		if !want(k) || math.IsNaN(v[i]) {
			continue
		}
		x := Value{Mean: v[i], Min: v[i], Max: v[i], N: 1}
		if e := a.ext[i]; e.n > 0 {
			x.Min, x.Max, x.N = math.Min(e.min, v[i]), math.Max(e.max, v[i]), e.n
		}
		f.Vals[k] = x
	}
}

// held returns the values for keys of the hour of version 1.x the part lies in (Figures.Shown),
// nil without one. Stored values that are there by minute are not held: a gap in them is one.
func held(a *acc, keys []metrics.Key) map[metrics.Key]Value {
	if a.hold == nil {
		return nil
	}
	h := newAcc(a.hold.TS, a.hold.TS+a.hold.Span)
	h.whole(a.hold, true)
	h.unit(unitOf(a.hold))
	f := figuresOf(h, started{}, keys)
	out := map[metrics.Key]Value{}
	for _, k := range keys {
		derived := false
		for _, d := range derivedKeys {
			derived = derived || d == k
		}
		if v := f.Vals[k]; v.N > 0 && (derived || a.holdVals) {
			out[k] = v
		}
	}
	return out
}
