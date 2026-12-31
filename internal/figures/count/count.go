// Package count is the counter of the core of version 2 (SPEC 3, 8): it turns the
// files of the receiver (the four formats of dump1090: aircraft.json, stats.json,
// receiver.json, status.json) and the values of this computer into figures.Blocks of
// 60 min (q60, q60_ac) and 1 min (q1). It knows nothing about files or the database.
//
// Time is the clock of the receiver: "now" of aircraft.json, as long as it is within
// TrustWithin of the clock of this computer; otherwise that clock plus the last plausible
// offset takes its place (receiverTime). No poll is dropped for its time; one that is earlier
// than the one before counts in the current periods. If the clock of this computer is set (clock.Watch), the
// current periods end and counting goes on in those of the new time, as after a restart. The other sources get the last "now"
// seen; only while aircraft.json stays away (silentAfter) the grid follows the clock of this
// computer from there, so that periods end and the values of this computer go on.
package count

import (
	"math"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/clock"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/metrics"
)

// Source names one of the files of the receiver (the names of the capture files).
type Source string

const (
	Aircraft Source = "aircraft"
	Stats    Source = "stats"
	Receiver Source = "receiver"
	Status   Source = "status"
)

const (
	// silentAfter: without aircraft.json for longer, the grid follows the clock of this computer.
	silentAfter = 5 * time.Second
	// TrustWithin: a "now" of the receiver further off the clock of this computer is replaced.
	TrustWithin = 60.0 // s
	// shiftSlack: while "now" is replaced, the steps of the receiver are kept as long as the
	// result stays this close to the clock of this computer plus the last plausible offset.
	shiftSlack = 5.0 // s
	// gapPolls: a pause of more than this many intervals leaves the message counters as
	// mere starting values (a restart of the decoder within it could not be seen).
	gapPolls = 3
	// minGap: a shorter pause is none, however often the file is read: the receiver writes it about once a second.
	minGap = 3.0 // s
	// posTolerance: see adsb.PosTolerance (the rule itself is adsb.IsNewPosition).
	posTolerance = adsb.PosTolerance
	heardWithin  = 60.0 // s: an aircraft counts as heard this long after its last message
	posFresh     = 15.0 // s: a position counts as current this long (tracker.PosStaleAfter)
	minStatsWin  = 30.0 // s: shorter windows of stats.json are dropped
	rssiAfter    = 180.0
)

// seen is what is known of an aircraft in the current sighting (SPEC 3: from its
// appearance in aircraft.json until it is gone).
type seen struct {
	msgs      int64   // messages by the decoder's count at the last poll
	positions int64   // positions counted in the sighting
	hasPos    bool    // lat/lon/pt below are set
	lat, lon  float64 // last position
	pt        float64 // time of the last position counted (or taken as starting value)
	msgOK     bool    // the sighting began while counting: its end may count for single_msg
	posOK     bool    // ... and no position can have been missed: single_pos
	gen       uint64  // poll that last had it
}

// Counter counts. It is safe for concurrent use.
type Counter struct {
	// Interval returns the poll interval of aircraft.json; nil means 1 s.
	Interval func() time.Duration
	// House returns the place used for the range when receiver.json has none.
	House func() (lat, lon float64, ok bool)
	// Stored returns the stored block of a period (nil = none, an error = not reachable). A
	// period the counter opens is merged with it: counted values are added to the stored
	// ones, so a restart or a receiver whose clock is behind completes a period instead of
	// replacing it. A period whose stored block could not be read is merged when it can.
	Stored func(ts, span int64) (*figures.Block, error)

	mu      sync.Mutex
	watch   clock.Watch
	hour    *figures.Block // current periods, both nil before the first value
	min     *figures.Block
	pending [metrics.NumKeys]figures.Val // values of min not yet in hour
	closed  []*figures.Block
	resumed []*figures.Block // stored open periods for the first periods (Resume)
	// unbased are the periods whose stored block could not be read yet (see Stored).
	unbased map[*figures.Block]bool

	lastNow   float64   // time of the last aircraft.json counted, 0 = none yet
	lastLocal time.Time // when it came
	lastRaw   float64   // its "now" as the receiver sent it
	offset    float64   // last plausible "now" minus the clock of this computer (s)
	shift     float64   // added to an implausible "now" (s)
	started   float64   // first "now"
	newSource bool      // the next aircraft.json is the first of another receiver: starting values only
	prevMsgs  int64
	msgsKnown bool
	gen       uint64
	ac        map[uint32]*seen
	plaus     *metrics.Plausibility

	rcvLoc struct {
		lat, lon float64
		ok       bool
	} // from receiver.json
	statsEnd   float64  // end of the last window of stats.json taken
	signalFrom float64  // receiver time of the last signal of stats.json
	rssiMin    bool     // the current minute has a signal taken from the aircraft
	hostTime   *float64 // "time" of the last status.json
}

// New returns an empty Counter.
func New() *Counter {
	return &Counter{ac: map[uint32]*seen{}, plaus: metrics.NewPlausibility()}
}

func unix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// clock returns the time for a value that is not aircraft.json, received at local. c.mu must be held.
func (c *Counter) clock(local time.Time) float64 {
	if c.lastNow == 0 {
		return unix(local)
	}
	if d := local.Sub(c.lastLocal); d > silentAfter || d < -silentAfter {
		return c.lastNow + d.Seconds()
	}
	return c.lastNow
}

// receiverTime returns the time of an aircraft.json with the receiver's "now" raw, received
// at local. A "now" within TrustWithin of the clock of this computer counts as it is and
// renews the offset. Otherwise the clock of this computer plus the last plausible offset
// takes its place: raw plus a shift that is set anew only when the result is more than
// shiftSlack off that, so the steps of the receiver (and the times of its positions) keep
// their spacing instead of the jitter of the arrival. c.mu must be held.
func (c *Counter) receiverTime(raw float64, local time.Time) float64 {
	own := unix(local)
	if math.Abs(raw-own) <= TrustWithin {
		c.offset, c.shift = raw-own, 0
		return raw
	}
	if want := own + c.offset; math.Abs(raw+c.shift-want) > shiftSlack {
		c.shift = want - raw
	}
	return raw + c.shift
}

func empty(b *figures.Block) bool {
	if b.Minutes() > 0 || b.Messages != 0 || b.PosADSB != 0 || b.PosMLAT != 0 || len(b.Hist) > 0 ||
		len(b.Ac) > 0 || b.SingleMsg != 0 || b.SinglePos != 0 {
		return false
	}
	for i := range b.Vals {
		if b.Vals[i].N > 0 {
			return false
		}
	}
	return true
}

// maxUnbased bounds the ended periods kept back while Stored fails (48 hours of minutes and hours).
const maxUnbased = 48*60 + 48

// take returns the block of a period: a resumed one of the same period, else a new one merged
// with the stored one if load is set and there is one.
func (c *Counter) take(ts, span int64, load bool) *figures.Block {
	for _, b := range c.resumed {
		if b.TS == ts && b.Span == span {
			return b
		}
	}
	for i, b := range c.closed { // ended just now, and the clock was set back
		if load && b.TS == ts && b.Span == span {
			c.closed = append(c.closed[:i:i], c.closed[i+1:]...)
			return b
		}
	}
	b := figures.NewBlock(ts, span)
	if span == figures.Minute {
		b.DirHist, b.Ac = nil, nil // not stored in q1
	}
	if load && c.Stored != nil {
		c.rebase(b)
	}
	return b
}

// rebase merges the stored block of b's period into b; if it cannot be read, b is tried again
// later (retry). c.mu must be held.
func (c *Counter) rebase(b *figures.Block) {
	s, err := c.Stored(b.TS, b.Span)
	if err != nil {
		if c.unbased == nil {
			c.unbased = map[*figures.Block]bool{}
		}
		c.unbased[b] = true
		return
	}
	delete(c.unbased, b)
	if s != nil {
		b.Add(s)
	}
}

// retry tries the periods without their stored block again. c.mu must be held.
func (c *Counter) retry() {
	for b := range c.unbased {
		c.rebase(b)
	}
}

// see notes a time of this computer and returns the one to count with. If the clock was set, everything that
// depends on it starts anew. c.mu must be held.
func (c *Counter) see(local time.Time) time.Time {
	now, step := c.watch.Look(local)
	if step == 0 {
		return now
	}
	c.endSightings()
	if c.min != nil {
		c.closeMinute()
		c.closeHour()
	}
	loc := c.rcvLoc
	c.reset()
	c.rcvLoc, c.newSource, c.lastNow = loc, false, 0
	return now
}

func (c *Counter) endSightings() {
	for id, st := range c.ac {
		c.endSighting(st)
		delete(c.ac, id)
	}
}

func (c *Counter) closeHour() {
	if !empty(c.hour) {
		c.closed = append(c.closed, c.hour)
	} else {
		delete(c.unbased, c.hour)
	}
	c.hour = nil
}

// closeMinute ends the current minute: its values go into the hour. c.mu must be held.
func (c *Counter) closeMinute() {
	for i := range c.pending {
		c.hour.Vals[i].Add(c.pending[i])
	}
	c.pending = [metrics.NumKeys]figures.Val{}
	if !empty(c.min) {
		c.closed = append(c.closed, c.min)
	} else {
		delete(c.unbased, c.min)
	}
	c.min, c.rssiMin = nil, false
}

// moveTo makes the periods containing t (UTC seconds) current. An earlier time stays in the
// current periods: a period once ended is never counted again. c.mu must be held.
func (c *Counter) moveTo(t int64) {
	ms, hs := figures.Start(t, figures.Minute), figures.Start(t, figures.Hour)
	if c.min != nil && ms <= c.min.TS {
		return
	}
	if c.min != nil {
		c.closeMinute()
	}
	if c.hour != nil && hs > c.hour.TS {
		c.closeHour()
	}
	if c.hour == nil {
		c.hour = c.take(hs, figures.Hour, true)
	}
	c.min = c.take(ms, figures.Minute, true)
	c.resumed = nil // only for the first periods
}

// put takes in one sample of a measured value. c.mu must be held.
func (c *Counter) put(k metrics.Key, v float64) {
	if k < 0 || int(k) >= metrics.NumKeys || math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	c.min.Vals[k].Take(v)
	c.pending[k].Take(v)
}

// Feed takes in one file of the receiver, received at local (the time of this computer).
// A document that cannot be read is an error and changes nothing.
func (c *Counter) Feed(src Source, body []byte, local time.Time) error {
	switch src {
	case Aircraft:
		s, err := adsb.Parse(body)
		if err != nil {
			return err
		}
		c.FeedAircraft(s, local)
	case Stats:
		s, err := adsb.ParseStats(body)
		if err != nil {
			return err
		}
		c.FeedStats(s, local)
	case Receiver:
		r, err := adsb.ParseReceiver(body)
		if err != nil {
			return err
		}
		c.FeedReceiver(r)
	case Status:
		h, err := adsb.ParseHost(body)
		if err != nil {
			return err
		}
		c.FeedStatus(h, local)
	}
	return nil
}

func secs(f *float64) float64 {
	if f == nil || *f < 0 {
		return 0
	}
	return *f
}

// location returns the place of the antenna. c.mu must be held.
func (c *Counter) location() (lat, lon float64, ok bool) {
	if c.rcvLoc.ok {
		return c.rcvLoc.lat, c.rcvLoc.lon, true
	}
	if c.House != nil {
		return c.House()
	}
	return 0, 0, false
}

// FeedAircraft takes in one parsed aircraft.json received at local (Feed parses it; the
// service passes the document its poller has parsed already).
func (c *Counter) FeedAircraft(s *adsb.Snapshot, local time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	local = c.see(local)
	var now float64
	if s.Now > 0 {
		if s.Now == c.lastRaw {
			return // the same "now" as the poll before: nothing new, not a sample
		}
		c.lastRaw = s.Now
		now = c.receiverTime(s.Now, local)
	} else if now = c.clock(local); c.lastNow > 0 && now <= c.lastNow {
		return // without "now": the same time as the poll before
	}
	interval := time.Second
	if c.Interval != nil {
		if d := c.Interval(); d > 0 {
			interval = d
		}
	}
	prev := c.lastNow
	if c.newSource {
		prev, c.newSource = 0, false // as after the start: no poll before, so all that is in view is a starting value
	}
	gap := prev > 0 && now-prev > math.Max(gapPolls*interval.Seconds(), minGap)
	if c.started == 0 {
		c.started = now
	}
	c.lastNow, c.lastLocal = now, local
	t := int64(math.Floor(now))
	c.moveTo(t)
	h, m := c.hour, c.min
	if t < m.TS {
		t = m.TS // earlier than the poll before: counts in the current periods
	}

	if c.msgsKnown && !gap {
		d := s.Messages - c.prevMsgs
		if d < 0 {
			d = s.Messages // the decoder started anew
		}
		if d > 0 {
			h.Messages += d
			m.Messages += d
			h.SetMinute(t)
			m.SetMinute(t)
		}
	}
	c.prevMsgs, c.msgsKnown = s.Messages, true

	c.gen++
	if gap {
		for _, st := range c.ac {
			st.posOK = false // positions in the pause were not seen
		}
	}
	lat0, lon0, located := c.location()
	heard, withPos, rssiN := 0, 0, 0
	rssiSum := 0.0
	for i := range s.Aircraft {
		a := &s.Aircraft[i]
		id, ok := figures.HexID(a.Hex)
		if !ok {
			continue
		}
		st := c.ac[id]
		known := st != nil
		if !known {
			st = &seen{msgOK: prev > 0, posOK: prev > 0 && !gap}
			c.ac[id] = st
		}
		st.gen = c.gen
		lastMsg := now - secs(a.Seen)
		if lastMsg > now-heardWithin {
			heard++
			if a.RSSI != nil {
				rssiSum += *a.RSSI
				rssiN++
			}
		}
		if a.HasPos() && secs(a.SeenPos) <= posFresh {
			withPos++
		}

		// Messages of the aircraft, by the decoder's count (only differences, like the total).
		var dm int64
		if known && !gap {
			if dm = a.Messages - st.msgs; dm < 0 {
				dm = a.Messages
			}
		} else if !known && prev > 0 && !gap {
			dm = a.Messages
		}
		st.msgs = a.Messages

		// A position is new if the receiver says so (seen_pos newer than the last one counted,
		// SPEC 3, AUDIT 7.7) or its coordinates changed. TIS-B positions do not count.
		grp := figures.NoPos
		var dist float64 = math.NaN()
		if a.HasPos() && !a.TISBPos {
			pt := now - secs(a.SeenPos)
			isNew := false
			if st.hasPos {
				isNew = adsb.IsNewPosition(pt-st.pt, *a.Lat != st.lat || *a.Lon != st.lon)
			} else {
				isNew = prev > 0 && pt > prev-posTolerance // came after the poll before
			}
			if isNew || !st.hasPos {
				st.pt = pt
			}
			st.lat, st.lon, st.hasPos = *a.Lat, *a.Lon, true
			if isNew {
				st.positions++
				if a.MLATPos {
					grp = figures.MLAT
					h.PosMLAT++
					m.PosMLAT++
				} else {
					grp = figures.ADSB
					h.PosADSB++
					m.PosADSB++
					ts := time.Unix(0, int64(pt*1e9))
					// Checked also without a place, so the next position has one to fit to.
					if fits := c.plaus.Check(a.Hex, *a.Lat, *a.Lon, ts); located && fits {
						d := geo.Haversine(lat0, lon0, *a.Lat, *a.Lon)
						if d <= metrics.MaxRangeM {
							sector := metrics.Sector(geo.Bearing(lat0, lon0, *a.Lat, *a.Lon))
							pti := int64(math.Floor(pt))
							h.Range(d, sector, pti)
							m.Range(d, -1, pti)
							dist = d
						}
					}
				}
			}
		}

		// The aircraft counts in the hour if it was heard in it.
		if grp == figures.NoPos && dm == 0 && lastMsg < float64(h.TS) {
			continue
		}
		ac := h.Aircraft(id)
		if grp > ac.Grp {
			ac.Grp = grp
		}
		ac.Messages += dm
		switch grp {
		case figures.ADSB:
			ac.PosADSB++
		case figures.MLAT:
			ac.PosMLAT++
		}
		if !math.IsNaN(dist) && (math.IsNaN(ac.MaxDistM) || dist > ac.MaxDistM) {
			ac.MaxDistM = dist
		}
		at := int64(math.Floor(lastMsg))
		if at < h.TS {
			at = h.TS
		}
		if at > t {
			at = t
		}
		if ac.First == 0 || at < ac.First {
			ac.First = at
		}
		if at > ac.Last {
			ac.Last = at
		}
	}
	// Sightings that ended: gone from aircraft.json.
	for id, st := range c.ac {
		if st.gen != c.gen {
			c.endSighting(st)
			delete(c.ac, id)
		}
	}
	c.plaus.Forget(time.Unix(0, int64(now*1e9)))

	c.put(metrics.Aircraft, float64(heard))
	c.put(metrics.WithPos, float64(withPos))
	// Without stats.json the signal is the mean over the aircraft; never both in a minute.
	from := c.signalFrom
	if from == 0 {
		from = c.started
	}
	if rssiN > 0 && now-from > rssiAfter {
		c.put(metrics.Signal, rssiSum/float64(rssiN))
		c.rssiMin = true
	}
}

// endSighting counts a sighting that ended in the current hour. c.mu must be held.
func (c *Counter) endSighting(st *seen) {
	if c.hour == nil {
		return
	}
	if st.msgOK && st.msgs == 1 {
		c.hour.SingleMsg++
	}
	if st.posOK && st.positions == 1 {
		c.hour.SinglePos++
	}
}

// FeedStats takes in a parsed stats.json received at local. A window is taken once; too
// short ones and those in which the decoder started are dropped.
func (c *Counter) FeedStats(s *adsb.Stats, local time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := s.Window()
	if s.End == nil || *s.End == c.statsEnd || w < minStatsWin || s.Restarted() {
		return
	}
	local = c.see(local)
	c.statsEnd = *s.End
	t := c.clock(local)
	c.moveTo(int64(math.Floor(t)))
	if s.Signal != nil {
		if c.rssiMin { // drop what was taken from the aircraft in this minute
			c.min.Vals[metrics.Signal] = figures.Val{}
			c.pending[metrics.Signal] = figures.Val{}
			c.rssiMin = false
		}
		c.signalFrom = t
		c.put(metrics.Signal, *s.Signal)
	}
	put := func(k metrics.Key, v *float64, f float64) {
		if v != nil {
			c.put(k, *v*f)
		}
	}
	put(metrics.Peak, s.PeakSignal, 1)
	put(metrics.Noise, s.Noise, 1)
	if s.StrongSignals != nil && s.Accepted != nil && *s.Accepted > 0 {
		c.put(metrics.Strong, *s.StrongSignals / *s.Accepted * 100)
	}
	put(metrics.Gain, s.GainDB, 1)
	put(metrics.NewAc, s.Tracks, 3600/w)
	put(metrics.NewSingle, s.SingleTracks, 3600/w)
	put(metrics.DecCPU, s.CPUMillis, 1/w/10) // ms per s, as % of one core
}

// FeedReceiver takes in a parsed receiver.json: the place of the antenna. A document
// without one (or "{}" for a missing file) leaves the place of the settings.
func (c *Counter) FeedReceiver(r *adsb.Receiver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rcvLoc.ok = r.Lat != nil && r.Lon != nil
	if c.rcvLoc.ok {
		c.rcvLoc.lat, c.rcvLoc.lon = *r.Lat, *r.Lon
	}
}

// FeedStatus takes in a parsed status.json of PiAware received at local. Its values count
// only when the file was renewed ("time" changed).
func (c *Counter) FeedStatus(h *adsb.Host, local time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h.Time == nil {
		return
	}
	renewed := c.hostTime != nil && *h.Time != *c.hostTime
	tm := *h.Time
	c.hostTime = &tm
	if !renewed {
		return
	}
	local = c.see(local)
	c.moveTo(int64(math.Floor(c.clock(local))))
	if h.Temp != nil {
		c.put(metrics.RcvTemp, *h.Temp)
	}
	if h.CPU != nil {
		c.put(metrics.RcvCPU, *h.CPU)
	}
}

// FeedSystem takes in values of this computer measured at local.
func (c *Counter) FeedSystem(vals map[metrics.Key]float64, local time.Time) {
	if len(vals) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	local = c.see(local)
	c.moveTo(int64(math.Floor(c.clock(local))))
	for k, v := range vals {
		c.put(k, v)
	}
}

// NewSource is called when the address of the receiver changed: its counters and aircraft
// are another's. Positions and messages start from new starting values.
func (c *Counter) NewSource() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reset()
}

// reset forgets all that later polls are compared with. c.mu must be held.
func (c *Counter) reset() {
	c.msgsKnown, c.prevMsgs = false, 0
	c.ac = map[uint32]*seen{}
	c.plaus = metrics.NewPlausibility()
	c.rcvLoc.ok, c.statsEnd, c.hostTime = false, 0, nil
	c.lastRaw, c.offset, c.shift = 0, 0, 0 // another clock: a new offset
	c.newSource = true
	if c.lastNow > 0 {
		// Another clock: the poll before is taken as the start of the current minute.
		if c.min != nil {
			c.lastNow = float64(c.min.TS) - 1e-3
		}
	}
	c.started, c.signalFrom = 0, 0
}

// Closed returns the periods that are over, at local by the clock of this computer, and
// forgets them. While aircraft.json comes, only aircraft.json ends periods.
func (c *Counter) Closed(local time.Time) []*figures.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	local = c.see(local)
	if c.min != nil && (c.lastNow == 0 || local.Sub(c.lastLocal) > silentAfter || local.Sub(c.lastLocal) < -silentAfter) {
		c.moveTo(int64(math.Floor(c.clock(local))))
	}
	c.retry()
	var out, held []*figures.Block
	for _, b := range c.closed {
		if c.unbased[b] {
			held = append(held, b) // not written before it has its stored block
		} else {
			out = append(out, b)
		}
	}
	if n := len(held) - maxUnbased; n > 0 {
		for _, b := range held[:n] {
			delete(c.unbased, b)
		}
		held = held[n:]
	}
	c.closed = held
	return out
}

// Unfinished returns the start of the first minute that Closed has not given out yet, still counted or just over
// (0 = none). Called after storing what Closed returned, it tells which stored minutes are complete.
func (c *Counter) Unfinished() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ts int64
	if c.min != nil {
		ts = c.min.TS
	}
	for _, b := range c.closed {
		if b.Span == figures.Minute && (ts == 0 || b.TS < ts) {
			ts = b.TS
		}
	}
	return ts
}

// Open returns copies of the periods still being counted (for writing them before they are
// over); empty ones are left out, and those whose stored block could not be read yet: written without it,
// they would replace it.
func (c *Counter) Open() []*figures.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retry()
	return c.open()
}

func (c *Counter) open() []*figures.Block {
	var out []*figures.Block
	if c.hour != nil && !c.unbased[c.hour] {
		h := c.hour.Clone()
		for i := range c.pending {
			h.Vals[i].Add(c.pending[i])
		}
		if !empty(h) {
			out = append(out, h)
		}
	}
	if c.min != nil && !c.unbased[c.min] && !empty(c.min) {
		out = append(out, c.min.Clone())
	}
	return out
}

// End ends all sightings (the service stops) and returns the open periods like Open.
func (c *Counter) End() []*figures.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retry()
	c.endSightings()
	return c.open()
}

// Resume continues stored periods (store LoadOpen): on start, the first periods that match
// one of bs continue it; while counting (metrics.db was replaced or cleared), the current
// periods are replaced by the matching ones of bs or by empty ones. Rows are always replaced
// as a whole and minutes count as bits, so nothing counts twice. What has ended but not yet
// been taken by Closed is dropped. The aircraft in view are kept: a position counted before
// is not counted again.
func (c *Counter) Resume(bs []*figures.Block) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumed = nil
	for _, b := range bs {
		c.resumed = append(c.resumed, b.Clone())
	}
	c.closed = nil
	if c.min == nil {
		return
	}
	hs, ms := c.hour.TS, c.min.TS
	c.hour, c.min = c.take(hs, figures.Hour, false), c.take(ms, figures.Minute, false)
	c.unbased = nil
	c.pending, c.rssiMin, c.resumed = [metrics.NumKeys]figures.Val{}, false, nil
}
