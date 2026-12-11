// Package daily counts the figures shown on the reception page: messages,
// distinct aircraft by their best kind of position, positions (ADS-B and MLAT),
// the largest range and the ADS-B positions by distance. It counts them per
// calendar day of the time zone of the settings and, by the same rules in the
// same pass, per slot of SlotLen, so that any window of slots adds up exactly.
// It also hands the positions and ranges of each minute to the metrics. Nothing
// is counted for the time before the counter runs.
package daily

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/metrics"
)

// DateFormat is the form of Day.Date.
const DateFormat = "2006-01-02"

// keepLast is how long the last position of an aircraft is remembered to tell a
// new position from the same one again, also across a few failed requests.
const keepLast = 5 * time.Minute

// Group is the best kind of position an aircraft had on a day; a higher group is
// better. The values are stored: never renumber them.
type Group uint8

const (
	NoPos  Group = iota // heard, but no position counted (also TIS-B only)
	MLAT                // at least one MLAT position, no ADS-B position
	ADSB                // at least one ADS-B position
	Groups = 3
)

// SlotLen is the length of a slot. Slots start at multiples of SlotLen since the
// Unix epoch, which are also the boundaries of every time zone's calendar days.
const SlotLen = 5 * time.Minute

// keepMinutes is how long the figures of a minute wait for TakeMinute.
const keepMinutes = 3 * time.Minute

// NumBands is the number of distance bands of the ADS-B positions.
const NumBands = 6

// bandLimitsM are the upper limits of all bands but the last (m).
var bandLimitsM = [NumBands - 1]float64{80e3, 160e3, 240e3, 320e3, 400e3}

// Band returns the distance band of a distance from the antenna (m).
func Band(m float64) int {
	for i, l := range bandLimitsM {
		if m < l {
			return i
		}
	}
	return NumBands - 1
}

// Day holds the figures of one calendar day.
type Day struct {
	Date     string          // DateFormat in the time zone of the settings
	Messages int64           // sum over the minutes of messages per second × 60
	Minutes  int             // minutes with messages
	PosADSB  int64           // new ADS-B positions
	PosMLAT  int64           // new MLAT positions
	Aircraft [Groups]int     // distinct aircraft by Group
	RangeM   float64         // largest plausible ADS-B distance from the antenna, 0 if none
	Bands    [NumBands]int64 // plausible ADS-B positions by Band
}

// Slot holds the figures of one slot, counted like those of a Day. An aircraft
// counts in the slot of its last message.
type Slot struct {
	TS       time.Time // start, UTC
	Messages int64
	Minutes  int
	PosADSB  int64
	PosMLAT  int64
	Aircraft [Groups]int
	RangeM   float64   // 0 if none
	RangeTS  time.Time // when the position of RangeM was taken; zero if none
	Bands    [NumBands]int64
}

// SlotHex is the group of one aircraft in one slot.
type SlotHex struct {
	TS    time.Time
	Hex   uint32 // see HexID
	Group Group
}

// MinuteFigures are the new positions and the ranges of one minute, for the
// metrics: the same positions the days and slots count.
type MinuteFigures struct {
	PosADSB   int64
	PosMLAT   int64
	RangeM    float64                  // 0 if none
	RangeMedM float64                  // median distance of the counted ADS-B positions, 0 if none
	Dirs      [metrics.Sectors]float64 // largest range per direction, 0 if none
}

// HexEntry is the group of one aircraft on one day.
type HexEntry struct {
	Date  string
	Hex   uint32 // see HexID
	Group Group
}

// Changes is what changed since the last Take: the whole figures of every day
// and slot changed, and every aircraft that is new on its day or in its slot or
// reached a better group there (an aircraft may appear more than once, the last
// entry has the best group).
type Changes struct {
	Days    []Day
	Hex     []HexEntry
	Slots   []Slot
	SlotHex []SlotHex
}

// Location is the place of the antenna; without it there is no range.
type Location struct {
	Lat, Lon float64
	OK       bool
}

// HexID returns the number of an ICAO address of six hex digits. Addresses that
// are not ICAO ("~" in front, readsb) get bit 24 set.
func HexID(hex string) (uint32, bool) {
	var flag uint32
	if strings.HasPrefix(hex, "~") {
		flag, hex = 1<<24, hex[1:]
	}
	if len(hex) != 6 {
		return 0, false
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v) | flag, true
}

type day struct {
	Day
	hex     map[uint32]Group // nil once the day is over: aircraft count only on the current day
	changed bool
}

func newDay(date string) *day { return &day{Day: Day{Date: date}, hex: map[uint32]Group{}} }

type slot struct {
	Slot
	hex     map[uint32]Group // nil once the slot is over
	changed bool
}

func newSlot(ts time.Time) *slot { return &slot{Slot: Slot{TS: ts}, hex: map[uint32]Group{}} }

// slotStart returns the start of the slot containing t.
func slotStart(t time.Time) time.Time { return t.Truncate(SlotLen).UTC() }

// put enters an aircraft into the set of a day or slot in group g, unless it is
// there in a better one, and reports whether that changed anything.
func put(set map[uint32]Group, counts *[Groups]int, id uint32, g Group) bool {
	if set == nil {
		return false
	}
	old, known := set[id]
	if known && old >= g {
		return false
	}
	if known {
		counts[old]--
	}
	set[id] = g
	counts[g]++
	return true
}

// minute is MinuteFigures while the minute is counted, with the distances the
// median is taken from.
type minute struct {
	MinuteFigures
	dists []float64
}

type lastPos struct {
	lat, lon float64
	at       time.Time // request that last had it
}

// Counter counts the current day. It keeps the day before as well, for minute
// values that arrive after midnight. It is safe for concurrent use.
type Counter struct {
	loc func() *time.Location

	mu      sync.Mutex
	cur     *day  // nil until the first value
	prev    *day  // nil if none
	done    []Day // days changed and dropped before Take
	pending []HexEntry
	last    map[string]lastPos // by hex
	plaus   *metrics.Plausibility

	curS, prevS *slot // like cur and prev
	doneS       []Slot
	pendingS    []SlotHex
	minutes     map[int64]*minute // by start of the minute, Unix seconds
}

// New creates a Counter; loc returns the time zone of the settings and is called
// with every value, so it should be cheap.
func New(loc func() *time.Location) *Counter {
	return &Counter{loc: loc, last: map[string]lastPos{}, plaus: metrics.NewPlausibility(),
		minutes: map[int64]*minute{}}
}

func (c *Counter) date(t time.Time) string { return t.In(c.loc()).Format(DateFormat) }

// dayAt returns the day a value of t belongs to. A later date begins a new day.
// A value for the day before goes there if late is set (a minute value that
// arrives after midnight); any other earlier date (clock or time zone changed)
// goes to the current day, so nothing is lost. c.mu must be held.
func (c *Counter) dayAt(t time.Time, late bool) *day {
	date := c.date(t)
	switch {
	case c.cur == nil:
		c.cur = newDay(date)
	case date == c.cur.Date:
	case late && c.prev != nil && date == c.prev.Date:
		return c.prev
	case date > c.cur.Date:
		if c.prev != nil && c.prev.changed {
			c.done = append(c.done, c.prev.Day)
		}
		c.prev, c.cur = c.cur, newDay(date)
		c.prev.hex = nil
	}
	return c.cur
}

// slotAt is dayAt for slots. c.mu must be held.
func (c *Counter) slotAt(t time.Time, late bool) *slot {
	ts := slotStart(t)
	switch {
	case c.curS == nil:
		c.curS = newSlot(ts)
	case ts.Equal(c.curS.TS):
	case late && c.prevS != nil && ts.Equal(c.prevS.TS):
		return c.prevS
	case ts.After(c.curS.TS):
		if c.prevS != nil && c.prevS.changed {
			c.doneS = append(c.doneS, c.prevS.Slot)
		}
		c.prevS, c.curS = c.curS, newSlot(ts)
		c.prevS.hex = nil
	}
	return c.curS
}

// minuteAt returns the figures of the minute containing t. c.mu must be held.
func (c *Counter) minuteAt(t time.Time) *minute {
	k := t.Truncate(time.Minute).Unix()
	m := c.minutes[k]
	if m == nil {
		m = &minute{}
		c.minutes[k] = m
	}
	return m
}

func secs(f *float64) time.Duration {
	if f == nil || *f < 0 {
		return 0
	}
	return time.Duration(*f * float64(time.Second))
}

// Poll counts one aircraft.json received at recv. A position counts when lat or
// lon differ from the last one of the aircraft; TIS-B positions do not count. An
// aircraft counts on the day (in the slot) of recv if its last message is from
// the same day (slot).
func (c *Counter) Poll(s *adsb.Snapshot, recv time.Time, at Location) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.dayAt(recv, false)
	sl := c.slotAt(recv, false)
	mf := c.minuteAt(recv)
	for hex, p := range c.last {
		if age := recv.Sub(p.at); age > keepLast || age < -keepLast {
			delete(c.last, hex)
		}
	}
	for k := range c.minutes {
		if age := recv.Sub(time.Unix(k, 0)); age > keepMinutes || age < -keepMinutes {
			delete(c.minutes, k)
		}
	}
	for i := range s.Aircraft {
		a := &s.Aircraft[i]
		g := NoPos
		if a.HasPos() {
			p, known := c.last[a.Hex]
			if known && p.lat == *a.Lat && p.lon == *a.Lon {
				p.at = recv
				c.last[a.Hex] = p
			} else {
				c.last[a.Hex] = lastPos{*a.Lat, *a.Lon, recv}
				switch {
				case a.MLATPos:
					d.PosMLAT++
					sl.PosMLAT++
					mf.PosMLAT++
					g, d.changed, sl.changed = MLAT, true, true
				case a.TISBPos:
				default:
					d.PosADSB++
					sl.PosADSB++
					mf.PosADSB++
					g, d.changed, sl.changed = ADSB, true, true
					c.ranged(d, sl, mf, a, recv.Add(-secs(a.SeenPos)), at)
				}
			}
		}
		last := recv.Add(-secs(a.Seen))
		if g > NoPos || c.date(last) == d.Date {
			c.see(d, a.Hex, g)
		}
		if g > NoPos || slotStart(last).Equal(sl.TS) {
			c.seeSlot(sl, a.Hex, g)
		}
	}
	c.plaus.Forget(recv)
}

// ranged counts a new ADS-B position taken at ts for range and bands if it fits
// to the one before: on the day, in the slot and in the minute. c.mu must be held.
func (c *Counter) ranged(d *day, sl *slot, mf *minute, a *adsb.Aircraft, ts time.Time, at Location) {
	if !c.plaus.Check(a.Hex, *a.Lat, *a.Lon, ts) || !at.OK {
		return
	}
	m := geo.Haversine(at.Lat, at.Lon, *a.Lat, *a.Lon)
	if m > metrics.MaxRangeM {
		return
	}
	b := Band(m)
	d.Bands[b]++
	d.RangeM = math.Max(d.RangeM, m)
	sl.Bands[b]++
	if m > sl.RangeM {
		sl.RangeM, sl.RangeTS = m, ts.UTC()
	}
	mf.RangeM = math.Max(mf.RangeM, m)
	mf.dists = append(mf.dists, m)
	n := metrics.Sector(geo.Bearing(at.Lat, at.Lon, *a.Lat, *a.Lon))
	mf.Dirs[n] = math.Max(mf.Dirs[n], m)
}

// see puts an aircraft on day d in group g, unless it is there in a better one.
// c.mu must be held.
func (c *Counter) see(d *day, hex string, g Group) {
	id, ok := HexID(hex)
	if ok && put(d.hex, &d.Aircraft, id, g) {
		d.changed = true
		c.pending = append(c.pending, HexEntry{d.Date, id, g})
	}
}

// seeSlot is see for slots. c.mu must be held.
func (c *Counter) seeSlot(sl *slot, hex string, g Group) {
	id, ok := HexID(hex)
	if ok && put(sl.hex, &sl.Aircraft, id, g) {
		sl.changed = true
		c.pendingS = append(c.pendingS, SlotHex{sl.TS, id, g})
	}
}

// Minute counts the record of one minute from the metrics collector: its mean
// messages per second for the whole minute. A minute without messages is a
// minute the receiver was not available. r may be nil.
func (c *Counter) Minute(r *metrics.Record) {
	if r == nil {
		return
	}
	v := r.Values[metrics.Msgs]
	if !v.OK() || v.Avg <= 0 {
		return
	}
	n := int64(math.Round(float64(v.Avg) * 60))
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.dayAt(r.TS, true)
	d.Messages += n
	d.Minutes++
	d.changed = true
	sl := c.slotAt(r.TS, true)
	sl.Messages += n
	sl.Minutes++
	sl.changed = true
}

// TakeMinute returns the figures of the minute starting at ts and forgets them;
// found is false if nothing was polled in that minute. The figures of a minute
// wait keepMinutes for it.
func (c *Counter) TakeMinute(ts time.Time) (m MinuteFigures, found bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := ts.Truncate(time.Minute).Unix()
	p := c.minutes[k]
	if p == nil {
		return m, false
	}
	delete(c.minutes, k)
	m = p.MinuteFigures
	if n := len(p.dists); n > 0 {
		sort.Float64s(p.dists)
		m.RangeMedM = (p.dists[(n-1)/2] + p.dists[n/2]) / 2
	}
	return m, true
}

// Apply puts the figures of the minute of r (see TakeMinute) into r: the new positions
// as PosADSB and PosMLAT per second, the largest and the median range and the largest one per direction. They
// replace what the collector measured, so that the graphs show the same positions and
// ranges as the days and slots. Without polls in that minute r is left alone. r may be nil.
func (c *Counter) Apply(r *metrics.Record) {
	if r == nil {
		return
	}
	m, found := c.TakeMinute(r.TS)
	if !found {
		return
	}
	per := float32(m.PosADSB) / 60
	r.Values[metrics.PosADSB] = metrics.Value{Avg: per, Min: per, Max: per}
	per = float32(m.PosMLAT) / 60
	r.Values[metrics.PosMLAT] = metrics.Value{Avg: per, Min: per, Max: per}
	put := func(k metrics.Key, d float64) {
		if d > 0 {
			r.Values[k] = metrics.Value{Avg: float32(d), Min: float32(d), Max: float32(d)}
		} else {
			r.Values[k] = metrics.NoValue()
		}
	}
	put(metrics.RangeMax, m.RangeM)
	put(metrics.RangeMed, m.RangeMedM)
	for i, d := range m.Dirs {
		put(metrics.RangeDir+metrics.Key(i), d)
	}
}

// Take returns what changed since the last call and forgets it.
func (c *Counter) Take() Changes {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := Changes{Days: c.done}
	c.done = nil
	for _, d := range []*day{c.prev, c.cur} {
		if d != nil && d.changed {
			ch.Days = append(ch.Days, d.Day)
			d.changed = false
		}
	}
	ch.Hex, c.pending = c.pending, nil
	ch.Slots, c.doneS = c.doneS, nil
	for _, s := range []*slot{c.prevS, c.curS} {
		if s != nil && s.changed {
			ch.Slots = append(ch.Slots, s.Slot)
			s.changed = false
		}
	}
	ch.SlotHex, c.pendingS = c.pendingS, nil
	return ch
}

// Current returns the figures of the day of now so far; the day is empty if
// nothing was counted for it yet.
func (c *Counter) Current(now time.Time) Day {
	c.mu.Lock()
	defer c.mu.Unlock()
	date := c.date(now)
	if c.cur != nil && c.cur.Date == date {
		return c.cur.Day
	}
	return Day{Date: date}
}

// Restore continues a day counted before, e.g. read back on start: its figures
// and its aircraft by group. It replaces every day counted so far and is meant
// to be called before the first value; slots are left alone (RestoreSlot).
func (c *Counter) Restore(d Day, hex map[uint32]Group) {
	c.mu.Lock()
	defer c.mu.Unlock()
	nd := newDay(d.Date)
	nd.Day = d
	nd.Aircraft = [Groups]int{}
	for id, g := range hex {
		if g < Groups {
			put(nd.hex, &nd.Aircraft, id, g)
		}
	}
	c.cur, c.prev, c.done, c.pending = nd, nil, nil, nil
}

// RestoreSlot continues a slot counted before like Restore does a day. It
// replaces every slot counted so far and is meant to be called before the first
// value.
func (c *Counter) RestoreSlot(s Slot, hex map[uint32]Group) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ns := newSlot(slotStart(s.TS))
	ns.Slot = s
	ns.TS = slotStart(s.TS)
	ns.Aircraft = [Groups]int{}
	for id, g := range hex {
		if g < Groups {
			put(ns.hex, &ns.Aircraft, id, g)
		}
	}
	c.curS, c.prevS, c.doneS, c.pendingS = ns, nil, nil, nil
}

// CurrentSlot returns the start of the slot of now (for RestoreSlot).
func CurrentSlot(now time.Time) time.Time { return slotStart(now) }

// Reset forgets all days and slots counted (the metrics were cleared). The last
// positions are kept, so a position not changed since is not counted again.
func (c *Counter) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur, c.prev, c.done, c.pending = nil, nil, nil, nil
	c.curS, c.prevS, c.doneS, c.pendingS = nil, nil, nil, nil
}
