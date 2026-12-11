package zone

import (
	"math"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

// bigRig has a zone of 100 km up to 15 240 m, so cruising aircraft are inside.
func bigRig(t *testing.T) *rig {
	r := newRig(t)
	r.p.RadiusM, r.p.HeightToM = 100_000, 15240
	return r
}

func withTrack(a adsb.Aircraft, trk float64) adsb.Aircraft {
	a.Track = &trk
	return a
}

// run feeds n seconds, track(i) gives the track for second i; returns the stored samples and the passes.
func run(r *rig, n int, mk func(i int) adsb.Aircraft) (stored []Sample, last Pass) {
	collect := func(ev []Event) {
		for _, e := range ev {
			stored = append(stored, e.Samples...)
			last = e.Pass
		}
	}
	for i := 0; i < n; i++ {
		collect(r.step(time.Second, mk(i)))
	}
	collect(r.m.CloseAll(r.now))
	return
}

func TestThinCruiseStraight(t *testing.T) {
	r := bigRig(t)
	st, p := run(r, 600, func(int) adsb.Aircraft { return withTrack(ac("a", 20, 11000), 90) })
	if len(st) > 21 || len(st) < 20 {
		t.Fatalf("stored %d samples, want about 21", len(st))
	}
	if p.PositionCount != 600 {
		t.Fatalf("position count %d, want all 600 received", p.PositionCount)
	}
	if !st[len(st)-1].TS.Equal(p.LastTS) {
		t.Fatalf("newest received sample not stored: %v vs %v", st[len(st)-1].TS, p.LastTS)
	}
	ascending(t, st)
}

func TestThinLowAltitudeKeepsAll(t *testing.T) {
	r := bigRig(t)
	st, _ := run(r, 300, func(int) adsb.Aircraft { return withTrack(ac("a", 20, 2900), 90) })
	if len(st) != 300 {
		t.Fatalf("stored %d, want 300", len(st))
	}
	// a climb from 0 to 3000 m stays complete
	r = bigRig(t)
	st, _ = run(r, 300, func(i int) adsb.Aircraft { return withTrack(ac("b", 20, float64(i)*10), 90) })
	if len(st) != 300 {
		t.Fatalf("climb: stored %d, want 300", len(st))
	}
}

func TestThinTurnAndClimbInCruise(t *testing.T) {
	r := bigRig(t)
	st, p := run(r, 300, func(i int) adsb.Aircraft { return withTrack(ac("a", 20, 11000), math.Mod(float64(i)*1, 360)) })
	for i := 1; i < len(st); i++ {
		if d := *st[i].Track - *st[i-1].Track; d > 4 {
			t.Fatalf("track gap %v between stored samples", d)
		}
	}
	if len(st) < 70 || p.PositionCount != 300 {
		t.Fatalf("stored %d, count %d", len(st), p.PositionCount)
	}
	// wrap-around 359 -> 1 is a change of 2 degrees only
	var th thinner
	mk := func(sec int, trk float64) Sample {
		h := 11000.0
		return Sample{TS: time.Unix(int64(sec), 0), HeightM: &h, Track: &trk}
	}
	if !th.keep(mk(0, 359)) {
		t.Fatal("first sample must be stored")
	}
	th.filter([]Sample{mk(0, 359)})
	if th.keep(mk(1, 1)) {
		t.Fatal("359 -> 1 is 2 degrees")
	}
	if !th.keep(mk(1, 3)) {
		t.Fatal("359 -> 3 is 4 degrees")
	}
	// altitude change above 10 m is kept
	r = bigRig(t)
	st, _ = run(r, 100, func(i int) adsb.Aircraft { return withTrack(ac("c", 20, 11000+float64(i)*11), 90) })
	if len(st) != 100 {
		t.Fatalf("climbing cruise: stored %d, want 100", len(st))
	}
}

func TestThinPendingHistory(t *testing.T) {
	r := bigRig(t)
	var stored []Sample
	var start Pass
	for i := 0; i < 400; i++ {
		d := 150.0 // outside
		if i >= 300 {
			d = 50
		}
		for _, e := range r.step(time.Second, withTrack(ac("a", d, 11000), 90)) {
			stored = append(stored, e.Samples...)
			if e.Kind == Started {
				start = e.Pass
			}
		}
	}
	if len(stored) > 20 {
		t.Fatalf("stored %d, want about 11 for the history plus 3 later", len(stored))
	}
	if start.PositionCount != 301 || start.MinDistM < 49_000 {
		t.Fatalf("count %d, min dist %v: key figures must come from all samples", start.PositionCount, start.MinDistM)
	}
}
