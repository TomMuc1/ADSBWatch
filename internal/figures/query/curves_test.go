package query

import (
	"math"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// rowsBuilder makes matching q60 and q1 rows minute by minute, the way the counter does.
type rowsBuilder struct {
	hours, mins map[int64]*figures.Block
}

func newRows() *rowsBuilder {
	return &rowsBuilder{hours: map[int64]*figures.Block{}, mins: map[int64]*figures.Block{}}
}

// minute adds the minute starting at ts: messages, positions (distances in km are ADS-B with
// a checked distance, mlat without) and one sample of the aircraft heard.
func (r *rowsBuilder) minute(ts, msgs int64, km []float64, mlat int64, ac float64) {
	get := func(m map[int64]*figures.Block, span int64) *figures.Block {
		s := figures.Start(ts, span)
		if m[s] == nil {
			m[s] = figures.NewBlock(s, span)
		}
		return m[s]
	}
	for _, b := range []*figures.Block{get(r.hours, figures.Hour), get(r.mins, figures.Minute)} {
		if msgs > 0 {
			b.Messages += msgs
			b.SetMinute(ts)
		}
		for _, d := range km {
			b.PosADSB++
			b.Range(d*1000, 0, ts)
		}
		b.PosMLAT += mlat
		if ac >= 0 {
			b.Vals[metrics.Aircraft].Take(ac)
		}
	}
}

func (r *rowsBuilder) source(extra []*figures.Block, now int64) *fake {
	f := &fake{cs: base, keep: now - int64(figures.KeepMinutes/time.Second)}
	for _, b := range r.hours {
		f.hours = append(f.hours, b)
	}
	for _, b := range r.mins {
		f.mins = append(f.mins, b)
	}
	f.hours = append(f.hours, extra...)
	return f
}

// curve is mean, min and max of a derived curve in a point; nil = a gap.
type curve *[3]float64

func c(mean, min, max float64) curve { return &[3]float64{mean, min, max} }

func checkCurve(t *testing.T, what string, k metrics.Key, p Figures, want curve) {
	t.Helper()
	v := p.Vals[k]
	if want == nil {
		if v.N != 0 {
			t.Errorf("%s %s: %+v, want a gap", what, k, v)
		}
		return
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9*math.Max(1, math.Abs(b)) }
	if v.N == 0 || !near(v.Mean, want[0]) || !near(v.Min, want[1]) || !near(v.Max, want[2]) {
		t.Errorf("%s %s: %+v, want mean %v min %v max %v", what, k, v, want[0], want[1], want[2])
	}
}

func TestCurves(t *testing.T) {
	day := base + 86400 // Tuesday
	h := day + 10*3600  // the first of two hours of version 2
	now := h + 2*3600
	r := newRows()
	r.minute(h, 600, []float64{10, 30}, 1, 10) // 10/s, 1 per aircraft, median 15 km (bin 10–15, linear)
	r.minute(h+60, 1200, []float64{50}, 0, 20) // 20/s, median 52.5 km
	r.minute(h+120, 0, nil, 0, -1)             // no messages: a gap
	r.minute(h+180, 300, nil, 0, 10)           // 5/s, 0.5 per aircraft
	r.minute(h+15*60, 60, nil, 0, 1)           // 1/s
	r.minute(h+3600, 6000, []float64{120}, 3, 50)

	// A converted hour of version 1.x before: 30 minutes, a band at 80 km.
	old := figures.NewBlock(h-3600, figures.Hour)
	old.Old = true
	old.Messages = 3600
	for i := 0; i < 30; i++ {
		old.Mask.Set(i)
	}
	old.Hist[16] = 4
	old.PosADSB = 4
	old.RangeMaxM, old.RangeMaxTS = 80000, h-3600
	old.DirHist = nil
	// An hour of version 2 older than 31 days (no minute rows): minutes 0–9 and 40–49.
	aged := figures.NewBlock(base-86400*40, figures.Hour)
	for _, i := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49} {
		aged.Mask.Set(i)
	}
	aged.Messages = 1200
	aged.Range(7000, 0, aged.TS)

	q := &Q{Src: r.source([]*figures.Block{old, aged}, now), Now: func() time.Time { return utc(now) }}
	series := func(from, to int64, step Step) []Figures {
		t.Helper()
		s, err := q.Series(Range{From: utc(from), To: utc(to)}, step, Want{})
		if err != nil {
			t.Fatal(err)
		}
		return s.Points
	}

	// Steps of a minute: each minute is its own unit.
	p := series(h, h+16*60, Step(time.Minute))
	checkCurve(t, "1 min, 0", metrics.Msgs, p[0], c(10, 10, 10))
	checkCurve(t, "1 min, 0", metrics.PosADSB, p[0], c(2.0/60, 2.0/60, 2.0/60))
	checkCurve(t, "1 min, 0", metrics.PosMLAT, p[0], c(1.0/60, 1.0/60, 1.0/60))
	checkCurve(t, "1 min, 0", metrics.MsgsPerAc, p[0], c(1, 1, 1))
	checkCurve(t, "1 min, 0", metrics.RangeMax, p[0], c(30000, 30000, 30000))
	checkCurve(t, "1 min, 0", metrics.RangeMed, p[0], c(15000, 15000, 15000))
	checkCurve(t, "1 min, 1", metrics.RangeMed, p[1], c(52500, 52500, 52500))
	for _, k := range derivedKeys {
		checkCurve(t, "1 min, 2", k, p[2], nil)
	}
	checkCurve(t, "1 min, 3", metrics.Msgs, p[3], c(5, 5, 5))
	checkCurve(t, "1 min, 3", metrics.MsgsPerAc, p[3], c(0.5, 0.5, 0.5))
	checkCurve(t, "1 min, 3", metrics.RangeMax, p[3], nil)

	// Steps of 15 minutes: means from the sums, min and max over the minutes.
	p = series(h, h+30*60, Step(15*time.Minute))
	m := 2100.0 / 180
	checkCurve(t, "15 min", metrics.Msgs, p[0], c(m, 5, 20))
	checkCurve(t, "15 min", metrics.PosADSB, p[0], c(3.0/180, 0, 2.0/60))
	checkCurve(t, "15 min", metrics.MsgsPerAc, p[0], c(m/(40.0/3), 0.5, 1))
	checkCurve(t, "15 min", metrics.RangeMax, p[0], c(50000, 30000, 50000))
	checkCurve(t, "15 min", metrics.RangeMed, p[0], c(32500, 15000, 52500)) // 10, 30, 50 km
	checkCurve(t, "15 min, 2", metrics.Msgs, p[1], c(1, 1, 1))

	// A step of an hour within 31 days still spreads over its minutes.
	p = series(h, now, Step(time.Hour))
	checkCurve(t, "1 h", metrics.Msgs, p[0], c(2160.0/240, 1, 20))
	checkCurve(t, "1 h, 2", metrics.Msgs, p[1], c(100, 100, 100))

	// A day: over hours, the converted one included; no median with converted rows.
	p = series(day, now, StepDay)
	checkCurve(t, "day", metrics.Msgs, p[0], c((3600.0+2160+6000)/((30+4+1)*60), 2, 100))
	checkCurve(t, "day", metrics.RangeMax, p[0], c(120000, 50000, 120000))
	checkCurve(t, "day", metrics.RangeMed, p[0], nil)
	checkCurve(t, "day", metrics.PosMLAT, p[0], c(4.0/(35*60), 0, 3.0/60))
	// The converted hour alone, as a step of 15 minutes: whole where it starts.
	p = series(h-3600, h-1800, Step(15*time.Minute))
	checkCurve(t, "old", metrics.Msgs, p[0], c(2, 2, 2))
	checkCurve(t, "old", metrics.RangeMax, p[0], c(80000, 80000, 80000))
	checkCurve(t, "old", metrics.RangeMed, p[0], nil)
	checkCurve(t, "old, 2", metrics.Msgs, p[1], nil)

	// An hour older than 31 days split in two: the rate of the hour in both halves, the
	// range where the hour starts.
	p = series(aged.TS, aged.TS+3600, Step(30*time.Minute))
	checkCurve(t, "aged", metrics.Msgs, p[0], c(1, 1, 1))
	checkCurve(t, "aged, 2", metrics.Msgs, p[1], c(1, 1, 1))
	checkCurve(t, "aged", metrics.RangeMax, p[0], c(7000, 7000, 7000))
	checkCurve(t, "aged, 2", metrics.RangeMax, p[1], nil)
	if p[0].Messages+p[1].Messages != 1200 {
		t.Errorf("aged: %d + %d messages", p[0].Messages, p[1].Messages)
	}

	// Only the keys asked for.
	s, err := q.Series(Range{From: utc(h), To: utc(now)}, Step(time.Hour), Want{Keys: []metrics.Key{metrics.Msgs}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Points[0].Vals[metrics.RangeMax].N != 0 || s.Points[0].Vals[metrics.Msgs].N == 0 {
		t.Error("keys")
	}
}
