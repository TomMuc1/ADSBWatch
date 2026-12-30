package zone

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
)

// withSeenPos sets seen_pos (seconds since the position was received).
func withSeenPos(a adsb.Aircraft, s float64) adsb.Aircraft {
	a.SeenPos = &s
	return a
}

// finish closes the pass and returns its count.
func finish(r *rig) Pass {
	var p Pass
	for _, e := range r.m.CloseAll(r.now) {
		p = e.Pass
	}
	return p
}

// A standing aircraft (same coordinates) that sends a new position every second counts every one.
func TestPositionCountStandingAircraftCountsEveryNewPosition(t *testing.T) {
	r := bigRig(t)
	for i := 0; i < 60; i++ {
		r.step(time.Second, withSeenPos(ac("a", 20, 11000), 0.3))
	}
	if p := finish(r); p.PositionCount != 60 {
		t.Fatalf("count %d, want 60", p.PositionCount)
	}
}

// The same position seen again with a rounded time that wobbles by 0.1 s counts once.
func TestPositionCountIgnoresRoundingWobble(t *testing.T) {
	r := bigRig(t)
	r.step(time.Second, withSeenPos(ac("a", 20, 11000), 0.5)) // position at now-0.5
	r.step(time.Second, withSeenPos(ac("a", 20, 11000), 1.4)) // the same one, 0.1 s later by rounding
	r.step(time.Second, withSeenPos(ac("a", 20, 11000), 2.5)) // and again, exactly equal
	r.step(time.Second, withSeenPos(ac("a", 20, 11000), 0.2)) // really new (2.3 s newer), same coordinates
	if p := finish(r); p.PositionCount != 2 {
		t.Fatalf("count %d, want 2", p.PositionCount)
	}
}

// Moving aircraft: positions between two polls are one, whatever the poll interval.
func TestPositionCountIndependentOfPollInterval(t *testing.T) {
	for _, step := range []time.Duration{time.Second, 5 * time.Second} {
		r := bigRig(t)
		n := 0
		for el := time.Duration(0); el < 100*time.Second; el += step {
			n++
			a := ac("a", 20+float64(n)*0.01, 11000)
			r.step(step, withSeenPos(a, 0.1))
		}
		if p := finish(r); p.PositionCount != n {
			t.Fatalf("poll every %v: count %d, want one per poll (%d)", step, p.PositionCount, n)
		}
	}
}

// Changed coordinates count even when the time stamp did not move beyond the tolerance.
func TestPositionCountMovedWithinTolerance(t *testing.T) {
	r := bigRig(t)
	r.step(time.Second, withSeenPos(ac("a", 20, 11000), 0.5))
	r.step(time.Second, withSeenPos(ac("a", 20.01, 11000), 1.4))
	if p := finish(r); p.PositionCount != 2 {
		t.Fatalf("count %d, want 2", p.PositionCount)
	}
}

func TestIsNewPosition(t *testing.T) {
	cases := []struct {
		d     float64
		moved bool
		want  bool
	}{{0, false, false}, {0.1, false, false}, {0.25, false, false}, {0.3, false, true}, {0, true, true}, {-1, false, false}}
	for _, c := range cases {
		if got := adsb.IsNewPosition(c.d, c.moved); got != c.want {
			t.Errorf("IsNewPosition(%v,%v)=%v", c.d, c.moved, got)
		}
	}
}

// The receiver writes its file every second, and an aircraft sends a position every 10 s: how often the file is
// read makes no difference, neither for what is counted nor for what is stored.
func TestPollIntervalStoresTheSamePositions(t *testing.T) {
	for _, every := range []time.Duration{200 * time.Millisecond, time.Second, 5 * time.Second} {
		start := time.Unix(1_700_000_000, 0)
		now := start
		tr, m := tracker.New(tracker.Config{}), New()
		polls, asked := 0, false
		p := poller.New(func(context.Context) ([]byte, error) {
			if asked = !asked; !asked {
				return nil, record.ErrEnd // one poll per Run
			}
			polls++
			file := math.Floor(now.Sub(start).Seconds())
			sent := math.Floor(file/10) * 10
			return []byte(fmt.Sprintf(`{"now":%.1f,"messages":1,"aircraft":[{"hex":"aaaaaa","lat":%.4f,"lon":8,"alt_baro":2000,"seen":0,"seen_pos":%.1f}]}`,
				float64(start.Unix())+file, 50+sent/1e5, file-sent)), nil
		}, tr.Update)
		stored := 0
		p.Interval = time.Microsecond
		p.Now = func() time.Time { return now.Add(time.Duration(polls%7) * time.Millisecond) } // jitter of the network
		var last Pass
		for ; now.Sub(start) < 100*time.Second; now = now.Add(every) {
			p.Run(context.Background())
			for _, e := range m.Tick(tr.All(), p.Now(), params()) {
				stored += len(e.Samples)
				last = e.Pass
			}
		}
		for _, e := range m.CloseAll(now) {
			stored += len(e.Samples)
			last = e.Pass
		}
		if last.PositionCount != 10 || stored != 10 {
			t.Errorf("read every %v: %d positions counted, %d stored, want 10", every, last.PositionCount, stored)
		}
	}
}

// The file is read twice between two ticks, and the time of the position wobbles back: still one position.
func TestSamePositionReadTwiceBetweenTicks(t *testing.T) {
	r := newRig(t)
	stored := 0
	for i := 0; i < 5; i++ {
		a := ac("a", 1+float64(i)/100, 500)
		r.now = r.now.Add(time.Second)
		r.tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{withSeenPos(a, 0.3)}}, r.now)
		r.now = r.now.Add(time.Second)
		for _, wobble := range []float64{1.305, 1.3} {
			r.tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{withSeenPos(a, wobble)}}, r.now)
			stored += samples(r.m.Tick(r.tr.All(), r.now, r.p))
		}
	}
	stored += samples(r.m.CloseAll(r.now))
	if stored != 5 {
		t.Errorf("%d positions stored, want 5", stored)
	}
}
