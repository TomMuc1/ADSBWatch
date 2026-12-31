package query

import (
	"math"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// mixed is a metrics.db as an update from 1.x leaves it, around base (the update):
//
//	-12 h to -3 h  hours of 1.x, without the one at -8 h (nothing received)
//	 -3 h to 0     hours of 1.x with their minutes, which hold only stored values; 20 minutes are missing
//	  0 to +12 h   version 2, without the minutes from 5:10 to 5:30
func mixed() (*Q, *fake) {
	w := invent(12, 9)
	const gap = 5*3600 + 600
	for m := range w.msgs {
		if m >= base+gap && m < base+gap+1200 {
			delete(w.msgs, m)
		}
	}
	pos := w.pos[:0]
	for _, p := range w.pos {
		if p.t < base+gap || p.t >= base+gap+1200 {
			pos = append(pos, p)
		}
	}
	w.pos = pos
	hours, mins := w.rows()
	for h := int64(-12); h < 0; h++ {
		if h == -8 {
			continue
		}
		b := figures.NewBlock(base+h*3600, figures.Hour)
		b.Old, b.DirHist = true, nil
		b.Messages, b.PosADSB = 3600*(100-h), 3600*10
		b.Hist[figures.Bin(80e3)] = b.PosADSB
		b.RangeMaxM, b.RangeMaxTS = float64(200000-1000*h), b.TS+300
		for m := int64(0); m < 60; m++ {
			b.SetMinute(b.TS + m*60)
		}
		b.Vals[metrics.Signal] = figures.Val{Sum: float64(h) * 60, N: 60, Min: float32(h - 1), Max: float32(h + 1)}
		b.Vals[metrics.Aircraft] = figures.Val{Sum: 50 * 60, N: 60, Min: 40, Max: 60}
		hours = append(hours, b)
		for m := int64(0); h >= -3 && m < 60; m++ {
			if h == -2 && m >= 20 && m < 40 {
				continue
			}
			x := figures.NewBlock(b.TS+m*60, figures.Minute)
			x.Old = true
			x.Vals[metrics.Signal].Take(float64(h))
			x.Vals[metrics.Aircraft].Take(float64(40 + m%2*20)) // 50 in the mean
			mins = append(mins, x)
		}
	}
	src := &fake{hours: hours, mins: mins, cs: base - 12*3600}
	return &Q{Src: src, Now: func() time.Time { return utc(base + 12*3600) }}, src
}

// The directions of version 2 are there although the range also holds hours of 1.x.
func TestMixedDirections(t *testing.T) {
	q, _ := mixed()
	now := q.Now()
	want, err := q.Directions(Range{From: utc(base), To: now})
	if err != nil {
		t.Fatal(err)
	}
	got, err := q.Directions(Range{From: utc(base - 12*3600), To: now})
	if err != nil {
		t.Fatal(err)
	}
	if want.MaxM == ([figures.Sectors]float64{}) || got.MaxM != want.MaxM || got.MedM != want.MedM {
		t.Errorf("directions with hours of 1.x:\n%v\nwant those of version 2:\n%v", got.MaxM, want.MaxM)
	}
	if !got.Old || got.PartialSince.Unix() != base {
		t.Errorf("head %+v, want partial since the update", got.Head)
	}
}

// Every step of an hour of 1.x shows the value of the hour with its minimum and maximum; nothing
// received stays a gap, and the values themselves do not change.
func TestMixedCurves(t *testing.T) {
	q, src := mixed()
	keys := []metrics.Key{metrics.Msgs, metrics.PosADSB, metrics.MsgsPerAc, metrics.RangeMax, metrics.RangeMed,
		metrics.Aircraft, metrics.Signal}
	for _, step := range []time.Duration{time.Minute, 2 * time.Minute, 15 * time.Minute} {
		// The range starts inside an hour of 1.x, which counts for the curve but not for the sums.
		from := base - 12*3600 + 1800
		s, err := q.Series(Range{From: utc(from), To: q.Now()}, Step(step), Want{Keys: keys})
		if err != nil {
			t.Fatal(err)
		}
		var messages, signals int64
		for _, p := range s.Points {
			messages += p.Messages
			signals += p.Vals[metrics.Signal].N
			at := p.From.Unix() - base
			h := int64(math.Floor(float64(at) / 3600))
			switch {
			case h == -8:
				for _, k := range keys {
					if p.Shown(k).N != 0 {
						t.Errorf("%v %d: %v in an hour without data", step, at, k)
					}
				}
			case h < 0:
				rate := p.Shown(metrics.Msgs)
				if rate.N == 0 || rate.Mean != float64(100-h) || rate.Min != rate.Mean || rate.Max != rate.Mean {
					t.Errorf("%v %d: messages %+v, want %d", step, at, rate, 100-h)
				}
				if r := p.Shown(metrics.RangeMax); r.Mean != float64(200000-1000*h) {
					t.Errorf("%v %d: range %+v", step, at, r)
				}
				if p.Shown(metrics.MsgsPerAc).Mean != float64(100-h)/50 {
					t.Errorf("%v %d: messages per aircraft %+v", step, at, p.Shown(metrics.MsgsPerAc))
				}
				if p.Shown(metrics.RangeMed).N != 0 {
					t.Errorf("%v %d: 1.x had no median range", step, at)
				}
				sig := p.Shown(metrics.Signal)
				if gap := h == -2 && at >= -2*3600+1200 && at+int64(step/time.Second) <= -2*3600+2400; gap != (sig.N == 0) {
					t.Errorf("%v %d: signal %+v, gap %v", step, at, sig, gap)
				}
				if h < -3 && (sig.Mean != float64(h) || sig.Min != float64(h-1) || sig.Max != float64(h+1)) {
					t.Errorf("%v %d: signal %+v, want that of the hour", step, at, sig)
				}
			default:
				for _, k := range keys {
					if p.Shown(k) != p.Vals[k] {
						t.Errorf("%v %d: %v of version 2 filled up", step, at, k)
					}
				}
				if at >= 5*3600+900 && at < 5*3600+1800 && p.Shown(metrics.Msgs).N != 0 {
					t.Errorf("%v %d: the outage of version 2 is gone", step, at)
				}
			}
		}
		var wantMsgs, wantSignals int64
		for _, b := range src.hours {
			if b.TS >= from {
				wantMsgs += b.Messages
				if b.TS < base-3*3600 {
					wantSignals += b.Vals[metrics.Signal].N
				}
			}
		}
		for _, b := range src.mins {
			wantSignals += b.Vals[metrics.Signal].N
		}
		if messages != wantMsgs || signals != wantSignals {
			t.Errorf("%v: %d messages, %d signal values, want %d and %d: shown values were counted", step, messages, signals, wantMsgs, wantSignals)
		}
	}
}

// The band of the last days also takes the value of an hour of 1.x for each of its steps.
func TestMixedReference(t *testing.T) {
	src := &fake{cs: base}
	for h := int64(0); h < 24; h++ {
		b := figures.NewBlock(base+h*3600, figures.Hour)
		b.Old, b.Messages = true, 3600*(10+h)
		for m := int64(0); m < 60; m++ {
			b.SetMinute(b.TS + m*60)
		}
		src.hours = append(src.hours, b)
	}
	now := utc(base + 2*86400)
	q := &Q{Src: src, Now: func() time.Time { return now }}
	vals, err := q.Reference(Range{From: utc(base + 86400), To: now}, Step(2*time.Minute), metrics.Msgs)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range vals {
		if want := float64(10 + i/30); v.N != 1 || v.Mean != want {
			t.Fatalf("step %d: %+v, want %v", i, v, want)
		}
	}
	if len(vals) != 720 {
		t.Errorf("%d steps", len(vals))
	}
}
