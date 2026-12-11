package metrics

import (
	"math"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/tracker"
)

const (
	// SampleEvery is the interval at which the collector is meant to be fed.
	SampleEvery = 5 * time.Second

	heardWithin    = 60 * time.Second // an aircraft counts this long after its last message
	minStatsWindow = 30.0             // s; shorter statistics windows are dropped
	rssiAfter      = 3 * time.Minute  // without a signal from stats.json: use the aircraft's rssi
)

// Sample is the state of the receiver and the computer at one moment.
type Sample struct {
	Now       time.Time
	Online    bool    // the last request for aircraft.json worked
	MsgPerSec float64 // NaN if not known yet
	Aircraft  []tracker.Track
	Stats     *adsb.Stats // statistics not seen before, or nil

	System map[Key]float64 // values of this computer, also kept while offline
}

type accumulator struct {
	sum, min, max float64
	n             int
}

// Collector turns samples into one record per minute. It is not safe for
// concurrent use.
type Collector struct {
	start      time.Time // start of the current minute; zero if none
	acc        [NumKeys]accumulator
	signalFrom time.Time // when stats.json last delivered a signal
}

// NewCollector creates an empty Collector.
func NewCollector() *Collector { return &Collector{} }

// Add takes over a sample. When it belongs to another minute than the one
// before, the finished record of that minute is returned, else nil.
func (c *Collector) Add(s Sample) *Record {
	var done *Record
	if m := s.Now.Truncate(time.Minute); !m.Equal(c.start) {
		done = c.Flush()
		c.start = m
	}
	for k, v := range s.System {
		c.put(k, v)
	}
	if s.Online {
		c.reception(s)
	} else {
		c.statistics(s) // a single failed request must not cost the statistics of a minute
	}
	return done
}

// Flush returns the record of the minute begun, nil if it has no value, and
// starts afresh.
func (c *Collector) Flush() *Record {
	if c.start.IsZero() {
		return nil
	}
	r := &Record{TS: c.start, Values: NoValues()}
	found := false
	for k, a := range c.acc {
		if a.n == 0 {
			continue
		}
		found = true
		r.Values[k] = Value{float32(a.sum / float64(a.n)), float32(a.min), float32(a.max)}
	}
	c.start, c.acc = time.Time{}, [NumKeys]accumulator{}
	if !found {
		return nil
	}
	return r
}

func (c *Collector) put(k Key, v float64) {
	if k < 0 || int(k) >= NumKeys || math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	a := &c.acc[k]
	if a.n == 0 || v < a.min {
		a.min = v
	}
	if a.n == 0 || v > a.max {
		a.max = v
	}
	a.sum += v
	a.n++
}

func (c *Collector) reception(s Sample) {
	heard, withPos, rssiN := 0, 0, 0
	rssiSum := 0.0
	for i := range s.Aircraft {
		a := &s.Aircraft[i]
		if s.Now.Sub(a.LastSeen) > heardWithin {
			continue
		}
		heard++
		if a.RSSI != nil {
			rssiSum += *a.RSSI
			rssiN++
		}
		if a.PosFresh(s.Now) {
			withPos++
		}
	}
	c.put(Msgs, s.MsgPerSec)
	c.put(Aircraft, float64(heard))
	c.put(WithPos, float64(withPos))
	if heard > 0 {
		c.put(MsgsPerAc, s.MsgPerSec/float64(heard))
	}
	c.statistics(s)
	// Without stats.json the signal is the mean over the aircraft. Both are never
	// mixed within a minute.
	if since := s.Now.Sub(c.signalFrom); rssiN > 0 && (c.signalFrom.IsZero() || since > rssiAfter || since < -rssiAfter) {
		c.put(Signal, rssiSum/float64(rssiN))
	}
}

func (c *Collector) statistics(s Sample) {
	st := s.Stats
	if st == nil {
		return
	}
	w := st.Window()
	if w < minStatsWindow || st.Restarted() {
		return
	}
	put := func(k Key, v *float64, factor float64) {
		if v != nil {
			c.put(k, *v*factor)
		}
	}
	if st.Signal != nil {
		// Drop what was taken from the aircraft before the first statistics.
		if c.signalFrom.IsZero() || s.Now.Sub(c.signalFrom) > rssiAfter {
			c.acc[Signal] = accumulator{}
		}
		c.signalFrom = s.Now
		c.put(Signal, *st.Signal)
	}
	put(Peak, st.PeakSignal, 1)
	put(Noise, st.Noise, 1)
	if st.StrongSignals != nil && st.Accepted != nil && *st.Accepted > 0 {
		c.put(Strong, *st.StrongSignals / *st.Accepted * 100)
	}
	put(Gain, st.GainDB, 1)
	put(NewAc, st.Tracks, 3600/w)
	put(NewSingle, st.SingleTracks, 3600/w)
	put(DecCPU, st.CPUMillis, 1/w/10) // ms per s, as % of one core
}
