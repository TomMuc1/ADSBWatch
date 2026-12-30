package zone

import (
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/clock"
	"adsbwatch/internal/tracker"
)

// When the clock is set while an aircraft is in the zone, its overflight ends in the time before and a new one
// begins after; none ends before it began, and no position is in both. Whether the poll or the tick sees it first
// does not matter.
func TestClockIsSet(t *testing.T) {
	old := clock.Even
	defer func() { clock.Even = old }()
	for _, jump := range []time.Duration{10 * time.Minute, -10 * time.Minute, 24 * time.Hour, -24 * time.Hour, 90 * time.Second, -90 * time.Second} {
		for _, order := range []string{"poll first", "tick first", "tick with a time from before", "between time and tracks"} {
			even := time.Duration(0)
			clock.Even = func(at time.Time) (time.Duration, bool) { return even, true }
			tr, m := tracker.New(tracker.Config{}), New()
			set := time.Duration(0)
			wall := func() time.Time { return time.Unix(1_700_000_000, 0).Add(even + set) }
			poll := func() {
				a := ac("abc123", 1+even.Seconds()/1000, 500)
				a.SeenPos = f64(0.2)
				tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{a}}, wall())
			}
			var ev []Event
			tick := func(now time.Time) {
				ev = append(ev, m.Tick(tr.All(), now, params())...)
			}
			run := func(n int) {
				for i := 0; i < n; i++ {
					even += time.Second
					poll()
					tr.See(wall())
					tick(wall())
				}
			}
			change := func(to time.Duration) {
				before := wall()
				even += time.Second
				switch order {
				case "poll first":
					set = to
				case "tick first":
					set = to
					tr.See(wall())
					tick(wall())
				case "tick with a time from before":
					even -= time.Second
					now := before
					even += time.Second
					set = to
					poll()
					ev = append(ev, m.Tick(tr.All(), now, params())...)
				case "between time and tracks":
					tr.See(before)
					set = to
					poll()
					tick(before.Add(time.Second))
				}
			}
			run(100)
			change(jump)
			run(100)
			change(0)
			run(400)
			ev = append(ev, m.CloseAll(wall())...)

			closed, total := 0, 0
			for _, e := range ev {
				p := e.Pass
				if p.LastTS.Before(p.FirstTS) || !p.ZoneLeaveTS.IsZero() && p.ZoneLeaveTS.Before(p.ZoneEnterTS) || p.ZoneInside < 0 || p.LastTS.Sub(p.FirstTS) > 10*time.Minute {
					t.Fatalf("%v, %s: from %v to %v, inside %v", jump, order, p.FirstTS, p.LastTS, p.ZoneInside)
				}
				if e.Kind == Closed {
					closed++
					total += p.PositionCount
				}
			}
			if closed != 3 {
				t.Errorf("%v, %s: %d overflights, want 3", jump, order, closed)
			}
			if total < 590 || total > 603 {
				t.Errorf("%v, %s: %d positions of 600 polls", jump, order, total)
			}
		}
	}
}

func f64(v float64) *float64 { return &v }
