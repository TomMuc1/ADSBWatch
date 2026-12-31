package query

import (
	"math"
	"sort"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// How the reception of the last 24 hours is compared with the usual one. The traffic changes from day to day by a
// third and more, these two values hardly do while the antenna is the same: the median of the largest range of each
// hour and the messages per aircraft.
const (
	healthDays     = 14 // days before the window that make up the usual
	healthMinDays  = 7  // of them with enough data
	healthMinHours = 18 // hours with data in 24
	healthMinMins  = 30 // minutes with messages in such an hour
	healthMinAc    = 5  // aircraft in the mean
)

// Health compares the 24 hours before End with the usual. OK is false where nothing can be said: too few hours, days or
// aircraft. Only rows of version 2 count.
type Health struct {
	End                    time.Time
	OK                     bool
	Range, PerAc           float64 // m; messages per second and aircraft
	UsualRange, UsualPerAc float64
}

type healthHour struct {
	ok           bool
	rangeM       float64 // 0 = no position
	rate, planes float64
}

// healthWindow returns the two values of 24 hours.
func healthWindow(hs []healthHour) (rangeM, perAc float64, ok bool) {
	var ranges []float64
	var rate, planes float64
	for _, h := range hs {
		if h.ok {
			ranges = append(ranges, h.rangeM)
			rate += h.rate
			planes += h.planes
		}
	}
	if n := len(ranges); n < healthMinHours || planes < healthMinAc*float64(n) {
		return 0, 0, false
	}
	return middle(ranges), rate / planes, true
}

// middle is the median; it sorts v.
func middle(v []float64) float64 {
	sort.Float64s(v)
	n := len(v)
	return (v[(n-1)/2] + v[n/2]) / 2
}

// Health returns the comparisons at the last n full hours, the newest last. It never writes.
func (q *Q) Health(n int) ([]Health, error) {
	const day = 24
	end := figures.Start(q.now().Unix(), figures.Hour)
	total := n - 1 + day*(healthDays+1)
	from := end - int64(total)*figures.Hour
	bs, _, err := q.Src.ReadNeeded(from, end, figures.Hour, store.NeedVals)
	if err != nil {
		return nil, err
	}
	hours := make([]healthHour, total)
	for _, b := range bs {
		ac := b.Vals[metrics.Aircraft]
		if b.Old || b.Span != figures.Hour || b.TS < from || b.TS >= end || b.Minutes() < healthMinMins || ac.N == 0 {
			continue
		}
		h := healthHour{ok: true, rate: float64(b.Messages) / float64(b.Minutes()*60), planes: ac.Sum / float64(ac.N)}
		if !math.IsNaN(b.RangeMaxM) {
			h.rangeM = b.RangeMaxM
		}
		hours[(b.TS-from)/figures.Hour] = h
	}
	out := make([]Health, n)
	for i := range out {
		last := day*healthDays + i // first hour of the window
		h := Health{End: time.Unix(from+int64(last+day)*figures.Hour, 0).UTC()}
		h.Range, h.PerAc, h.OK = healthWindow(hours[last : last+day])
		var ranges, perAc []float64
		for d := 1; d <= healthDays; d++ {
			if r, p, ok := healthWindow(hours[last-d*day : last-d*day+day]); ok {
				ranges, perAc = append(ranges, r), append(perAc, p)
			}
		}
		if len(ranges) < healthMinDays {
			h.OK = false
		} else {
			h.UsualRange, h.UsualPerAc = middle(ranges), middle(perAc)
			h.OK = h.OK && h.UsualRange > 0 && h.UsualPerAc > 0
		}
		out[i] = h
	}
	return out, nil
}
