package count

import (
	"testing"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// The clock of the computer, on which the receiver runs, too, is set and put right again. Every message counts
// once, in the time that the clock showed, and after the return there is no gap.
func TestClockIsSet(t *testing.T) {
	old := clock.Even
	defer func() { clock.Even = old }()
	const perSec = 10
	for _, jump := range []time.Duration{10 * time.Minute, -10 * time.Minute, 24 * time.Hour, -24 * time.Hour, 70 * time.Second, -70 * time.Second} {
		even := time.Duration(0)
		clock.Even = func(time.Time) (time.Duration, bool) { return even, true }
		// The database: a row is replaced as a whole.
		stored := map[[2]int64]*figures.Block{}
		c := newCounter()
		c.Stored = func(ts, span int64) (*figures.Block, error) {
			if b := stored[[2]int64{span, ts}]; b != nil {
				return b.Clone(), nil
			}
			return nil, nil
		}
		write := func(bs []*figures.Block) {
			for _, b := range bs {
				stored[[2]int64{b.Span, b.TS}] = b.Clone()
			}
		}
		start := time.Unix(t0+600, 0)
		set, msgs, counted := time.Duration(0), int64(5000), int64(0)
		wall := func() time.Time { return start.Add(even + set) }
		run := func(seconds int) {
			for i := 0; i < seconds; i++ {
				msgs += perSec
				c.FeedSystem(map[metrics.Key]float64{metrics.SysCPU: 5}, wall()) // before and after the poll, like the loop of the service
				if err := c.Feed(Aircraft, doc(float64(wall().UnixNano())/1e9-t0, msgs, ac{Hex: "3c6444", Lat: f(50.1), Lon: f(8.1), SeenPos: f(0), Messages: msgs}), wall()); err != nil {
					t.Fatal(err)
				}
				counted += perSec
				write(c.Closed(wall()))
				if i%60 == 0 {
					write(c.Open())
				}
				even += time.Second
			}
			write(c.Open())
		}
		run(305)
		counted -= perSec // the first poll is a starting value, after each change, too
		set = jump
		run(305)
		counted -= perSec
		set = 0
		back := wall()
		run(605)
		counted -= perSec

		var hours, minutes int64
		for k, b := range stored {
			if k[0] == figures.Hour {
				hours += b.Messages
			} else {
				minutes += b.Messages
				if b.Messages > 2*60*perSec {
					t.Errorf("%v: %d messages in one minute", jump, b.Messages)
				}
			}
		}
		if hours != counted || minutes != counted {
			t.Errorf("%v: %d messages in the hours and %d in the minutes, want %d", jump, hours, minutes, counted)
		}
		for m := figures.Start(back.Unix(), figures.Minute) + 60; m+60 <= wall().Unix(); m += 60 {
			if b := stored[[2]int64{figures.Minute, m}]; b == nil || b.Messages < 60*perSec {
				t.Errorf("%v: gap after the return, %d s", jump, m-back.Unix())
			}
		}
	}
}
