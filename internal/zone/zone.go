// Package zone implements the storage-zone state machine (SPEC 6). It turns the live
// tracks into "passes" and the position samples that belong to them. It has no
// database dependency: the writer (phase 4c) persists the events it returns.
//
// A pass is the whole flight (K7-4): every position from the first to the last reception,
// as soon as the aircraft was in the storage zone once and is one of the selected ones, in any
// order. An alert is enough by itself. Until then the positions are kept in memory (pending, at
// most MaxHistory). A flight ends after LostAfter without reception.
//
//	PENDING ─(zone + sel.)► IN_ZONE ──(not in zone)──► OUTSIDE ──(not seen for LostAfter)──► CLOSED
//	                           ▲                         │
//	                           └─────(in zone again)─────┘
package zone

import (
	"reflect"
	"sort"
	"strings"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/clock"
	"adsbwatch/internal/config"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/tracker"
)

const (
	// LostAfter: a flight ends when the aircraft was not seen for this long (SPEC 6).
	// A return after a longer gap starts a new flight.
	LostAfter = 5 * time.Minute
	// MaxHistory limits the positions kept per aircraft before it enters the zone.
	MaxHistory = 4 * time.Hour
)

// Params are the zone settings plus the house geometry.
type Params struct {
	HouseLat, HouseLon     float64
	RadiusM                float64
	HeightFromM, HeightToM float64 // flight altitude, m
	Selection              selection.Selection
	// Aircraft tells what the selection judges an aircraft by. Only asked for flights that are
	// not selected yet, and only with a selection.
	Aircraft func(*tracker.Track) selection.Aircraft
}

// area is the zone itself, for noticing a change.
func (p Params) area() [5]float64 {
	return [5]float64{p.HouseLat, p.HouseLon, p.RadiusM, p.HeightFromM, p.HeightToM}
}

func (p Params) selects(t *tracker.Track) bool {
	return p.Selection.SelectsAll() || p.Selection.Selects(p.Aircraft(t))
}

// ParamsFrom builds Params from the config; ok is false while the house is not fully set.
func ParamsFrom(c config.Config) (Params, bool) {
	if !c.HouseSet() {
		return Params{}, false
	}
	return Params{
		HouseLat: *c.House.Lat, HouseLon: *c.House.Lon,
		RadiusM: c.Zone.RadiusKm * 1000, HeightFromM: c.Zone.HeightFromM, HeightToM: c.Zone.HeightToM,
		Selection: c.Zone.Selection,
	}, true
}

// Sample is one stored position (columns of the positions table, SPEC 8).
type Sample struct {
	TS        time.Time
	Lat, Lon  float64
	AltBaroFt *float64
	AltGeomFt *float64
	HeightM   *float64 // flight altitude in m; nil when no altitude is known
	HeightSrc geo.HeightSource
	DistM     float64
	GSKt      *float64
	Track     *float64
	VRateFpm  *float64 // only known for the newest position of a tick
	Squawk    string
	RSSI      *float64
	Src       string // "adsb", "mlat" or "tisb"
	Emergency bool
	InZone    bool // inside the storage zone (not stored; used for the pass key figures)
}

// HeightLevelsM are the distances from the house (m) for which a pass keeps its lowest altitude;
// the search "closer and lower at once" works on them (SPEC 9).
var HeightLevelsM = [8]float64{1000, 2000, 5000, 10000, 20000, 50000, 100000, 200000}

// LevelHeights holds, for each of HeightLevelsM, the lowest flight altitude (m) of all positions
// within that distance; nil = none known.
type LevelHeights [8]*float64

// Add counts a position at distM from the house with flight altitude heightM.
func (l *LevelHeights) Add(distM, heightM float64) {
	for i, r := range HeightLevelsM {
		if distM <= r && (l[i] == nil || heightM < *l[i]) {
			v := heightM
			l[i] = &v
		}
	}
}

// Clone returns a copy that shares no values.
func (l LevelHeights) Clone() LevelHeights {
	for i, p := range l {
		if p != nil {
			v := *p
			l[i] = &v
		}
	}
	return l
}

// LevelFor returns the index of the smallest of HeightLevelsM that is at least distM, or -1 when
// distM is beyond the largest.
func LevelFor(distM float64) int {
	for i, r := range HeightLevelsM {
		if distM <= r {
			return i
		}
	}
	return -1
}

// Pass is the summary of one pass (columns of the passes table).
type Pass struct {
	Key         uint64 // in-memory identity, stable across Started/Updated/Closed
	Hex         string
	Callsign    string
	Category    string
	FirstTS     time.Time // first stored sample = first reception of the flight
	LastTS      time.Time // newest stored sample
	ZoneEnterTS time.Time // zero if it was never inside (stored for an alert)
	ZoneLeaveTS time.Time // zero while inside the zone and if it was never inside
	// ZoneInside is the time actually spent inside the zone up to LastTS: the sum of the
	// stretches from a first position inside to the next one outside (or to the last
	// position when the pass ends inside). Time outside between two visits does not count.
	ZoneInside    time.Duration
	MinDistM      float64  // key figures only from positions inside the zone; from all if there are none
	MinHeightM    *float64 // (search and statistics keep their meaning)
	MaxHeightM    *float64
	Levels        LevelHeights // lowest altitude within each distance step, from all positions (also those thinned out)
	Emergency     bool
	Squawks       []string
	Sources       string // seen sources as text in fixed order: "ADS-B, MLAT, TIS-B"
	PositionCount int
	Closed        bool
}

// Kind is the type of an Event.
type Kind int

const (
	Started Kind = iota + 1 // new pass; Samples holds the flight so far
	Updated                 // new samples for an open pass, or its summary changed
	Closed                  // pass finished; Samples holds at most the newest position when thinning left it out
)

func (k Kind) String() string {
	return [...]string{"", "started", "updated", "closed"}[k]
}

// Event tells the writer what to persist. Pass is a snapshot (safe to keep).
type Event struct {
	Kind    Kind
	Pass    Pass
	Samples []Sample // ascending time, never a timestamp twice per pass
}

type phase int

const (
	outside phase = iota // never in the zone so far
	inZone
	trailing // outside the zone again; the pass stays open until the aircraft is lost
)

type active struct {
	pass     Pass
	ph       phase
	all, in  figures       // key figures of all samples and of those inside the zone
	inDone   time.Duration // finished stretches inside the zone
	segStart time.Time     // start of the current stretch inside (while ph == inZone)
	lastSeen time.Time
	th       thinner // which received samples are stored
	// last position counted for PositionCount (adsb.IsNewPosition)
	cntTS          time.Time
	cntLat, cntLon float64
	cntOK          bool
}

// countsAsPosition reports whether s is a new received position by the one rule of the
// counter, and remembers it. TIS-B positions do not count.
func (a *active) countsAsPosition(s Sample) bool {
	if s.Src == "tisb" {
		return false
	}
	moved := !a.cntOK || s.Lat != a.cntLat || s.Lon != a.cntLon
	isNew := !a.cntOK || adsb.IsNewPosition(s.TS.Sub(a.cntTS).Seconds(), moved)
	if isNew {
		a.cntTS = s.TS
	}
	a.cntLat, a.cntLon, a.cntOK = s.Lat, s.Lon, true
	return isNew
}

// move follows the aircraft into and out of the zone; ts is the time of the position.
func (a *active) move(in bool, ts time.Time) {
	switch {
	case in && a.ph != inZone:
		if a.ph == outside {
			a.pass.ZoneEnterTS = ts
		}
		a.ph, a.segStart = inZone, ts
		a.pass.ZoneLeaveTS = time.Time{}
	case !in && a.ph == inZone:
		a.ph = trailing
		a.pass.ZoneLeaveTS = ts
		if ts.After(a.segStart) {
			a.inDone += ts.Sub(a.segStart)
		}
	}
}

// pendingFlight collects the positions of an aircraft that has not been in the zone yet or is
// not selected yet.
type pendingFlight struct {
	samples  []Sample // thinned, as they will be stored
	agg      active   // key figures of all received samples, and where it is
	selected bool     // was selected once
	th       thinner
	lastTS   time.Time // newest sample
	lastSeen time.Time
}

// Machine holds the state of all passes. Tick must be called from a single goroutine.
type Machine struct {
	seq     uint64
	watch   clock.Watch
	active  map[string]*active
	pending map[string]*pendingFlight
	inside  int // see InZone
	// what the pending flights were judged by
	area      [5]float64
	selection selection.Selection
}

// New creates an empty Machine.
func New() *Machine {
	return &Machine{active: map[string]*active{}, pending: map[string]*pendingFlight{}}
}

// Open returns the number of passes currently open (in zone or outside again).
func (m *Machine) Open() int { return len(m.active) }

// InZone returns the number of aircraft with a current position in the storage zone, selected or not, as of the
// last Tick. Like that it belongs to the tick goroutine.
func (m *Machine) InZone() int { return m.inside }

// countInside counts them; one that is not received any more is still followed for LostAfter, but not counted.
func (m *Machine) countInside(tracks []tracker.Track, now time.Time) {
	m.inside = 0
	for i := range tracks {
		t := &tracks[i]
		if !t.PosFresh(now) {
			continue
		}
		if a := m.active[t.Hex]; a != nil && a.ph == inZone {
			m.inside++
		} else if pf := m.pending[t.Hex]; a == nil && pf != nil && pf.agg.ph == inZone {
			m.inside++
		}
	}
}

// Pending returns the number of aircraft whose positions are kept without a pass so far.
func (m *Machine) Pending() int { return len(m.pending) }

func (p Params) sample(ts time.Time, lat, lon float64, geom, baro, gs, trk *float64, ground bool) (Sample, bool) {
	s := Sample{TS: ts, Lat: lat, Lon: lon, AltGeomFt: geom, AltBaroFt: baro, GSKt: gs, Track: trk}
	s.DistM = geo.Haversine(p.HouseLat, p.HouseLon, lat, lon)
	if h, src, ok := geo.FlightAltM(baro, geom, ground); ok {
		s.HeightM, s.HeightSrc = &h, src
	}
	s.InZone = p.contains(s)
	return s, s.InZone
}

// contains reports whether s lies in the zone by its distance and height. Radius 0 switches the
// storage zone off: nothing is in it, not even right above the house.
func (p Params) contains(s Sample) bool {
	return p.RadiusM > 0 && s.HeightM != nil && s.DistM <= p.RadiusM && *s.HeightM >= p.HeightFromM && *s.HeightM <= p.HeightToM
}

// current builds the sample of the newest position of t (with all fields that are only
// known for it) and reports whether it lies in the storage zone.
func (p Params) current(t *tracker.Track) (Sample, bool) {
	s, in := p.sample(t.PosTime, *t.Lat, *t.Lon, t.AltGeom, t.AltBaro, t.GS, t.Aircraft.Track, t.Ground)
	s.VRateFpm = t.BaroRate
	if s.VRateFpm == nil {
		s.VRateFpm = t.GeomRate
	}
	s.Squawk, s.RSSI, s.Src = t.Squawk, t.RSSI, t.Source()
	s.Emergency = t.IsEmergency()
	return s, in
}

// trailSamples converts ring-buffer points with from < TS < to (exclusive bounds, zero
// time = open) to samples.
func (p Params) trailSamples(t *tracker.Track, from, to time.Time) []Sample {
	var out []Sample
	for _, pt := range t.Trail {
		if (!from.IsZero() && !pt.TS.After(from)) || (!to.IsZero() && !pt.TS.Before(to)) {
			continue
		}
		s, _ := p.sample(pt.TS, pt.Lat, pt.Lon, pt.AltGeom, pt.AltBaro, pt.GS, pt.Track, pt.Ground)
		s.Src = pt.Src
		out = append(out, s)
	}
	return out
}

// sum updates the key figures of the pass and ZoneInside: the finished stretches plus, while
// inside, the current one up to the newest position.
func (a *active) sum() {
	f := a.in
	if f.n == 0 {
		f = a.all
	}
	a.pass.MinDistM, a.pass.MinHeightM, a.pass.MaxHeightM = f.dist, f.low, f.high
	d := a.inDone
	if a.ph == inZone && a.pass.LastTS.After(a.segStart) {
		d += a.pass.LastTS.Sub(a.segStart)
	}
	a.pass.ZoneInside = d
}

// figures are the key figures of some positions.
type figures struct {
	n         int
	dist      float64 // smallest
	low, high *float64
}

func (f *figures) add(s Sample) {
	if f.n == 0 || s.DistM < f.dist {
		f.dist = s.DistM
	}
	f.n++
	if s.HeightM == nil {
		return
	}
	v := *s.HeightM
	if f.low == nil || v < *f.low {
		f.low = &v
	}
	if f.high == nil || v > *f.high {
		f.high = &v
	}
}

func (a *active) absorb(t *tracker.Track, ss []Sample) {
	p := &a.pass
	if t != nil {
		if t.Flight != "" {
			p.Callsign = t.Flight
		}
		if t.Category != "" {
			p.Category = t.Category
		}
	}
	for _, s := range ss {
		a.all.add(s)
		if s.InZone {
			a.in.add(s)
		}
		if s.HeightM != nil {
			p.Levels.Add(s.DistM, *s.HeightM)
		}
		if s.Emergency {
			p.Emergency = true
		}
		if s.Squawk != "" {
			seen := false
			for _, q := range p.Squawks {
				seen = seen || q == s.Squawk
			}
			if !seen {
				p.Squawks = append(p.Squawks, s.Squawk)
			}
		}
		p.Sources = addSource(p.Sources, s.Src)
		if p.FirstTS.IsZero() || s.TS.Before(p.FirstTS) {
			p.FirstTS = s.TS
		}
		if s.TS.After(p.LastTS) {
			p.LastTS = s.TS
		}
		if a.countsAsPosition(s) {
			p.PositionCount++
		}
	}
}

// sourceOrder fixes the order of the source names in Pass.Sources.
var sourceOrder = [][2]string{{"adsb", "ADS-B"}, {"mlat", "MLAT"}, {"tisb", "TIS-B"}}

// addSource adds the sample source src ("adsb", "mlat", "tisb"; empty counts as ADS-B) to the text list.
func addSource(list, src string) string {
	if src == "" {
		src = "adsb"
	}
	for _, so := range sourceOrder {
		if so[0] == src && !strings.Contains(list, so[1]) {
			// rebuild in fixed order
			var out []string
			for _, o := range sourceOrder {
				if o[0] == src || strings.Contains(list, o[1]) {
					out = append(out, o[1])
				}
			}
			return strings.Join(out, ", ")
		}
	}
	return list
}

func snapshot(p Pass) Pass {
	p.Squawks = append([]string(nil), p.Squawks...)
	p.Levels = p.Levels.Clone()
	for _, f := range []**float64{&p.MinHeightM, &p.MaxHeightM} {
		if *f != nil {
			v := **f
			*f = &v
		}
	}
	return p
}

// Tick evaluates all tracks at server time now and returns the events to persist. The aircraft in
// alerted (hex) have just set off an alert: their flight is stored wherever they are and whether
// selected or not, unless the storage zone is switched off.
func (m *Machine) Tick(tracks []tracker.Track, now time.Time, p Params, alerted ...string) []Event {
	m.rejudge(p)
	var ev []Event
	now, step := m.watch.Look(now)
	if step != 0 { // the clock was set: what is running ends in the time before
		ev = m.CloseAll(now)
	}
	for i := range tracks {
		t := &tracks[i]
		if t.PosTime.Sub(now) > clock.Limit {
			continue // the clock is just being set, the next tick has seen it
		}
		a := m.active[t.Hex]
		if a == nil {
			alert := false
			for _, hex := range alerted {
				alert = alert || hex == t.Hex
			}
			if e, ok := m.collect(t, now, p, alert); ok {
				ev = append(ev, e)
			}
			continue
		}
		a.lastSeen = t.LastSeen
		if !t.PosFresh(now) {
			continue // a stale position neither enters nor leaves the zone
		}
		cur, in := p.current(t)
		before := a.pass
		a.move(in, cur.TS)
		// The whole flight is stored, also after leaving the zone.
		ss := p.trailSamples(t, a.pass.LastTS, cur.TS)
		if cur.TS.After(a.pass.LastTS) {
			ss = append(ss, cur)
		}
		a.absorb(t, ss)
		a.sum()
		stored := a.th.filter(ss)
		if len(ss) > 0 || a.pass.ZoneLeaveTS != before.ZoneLeaveTS || a.pass.Callsign != before.Callsign {
			ev = append(ev, Event{Kind: Updated, Pass: snapshot(a.pass), Samples: stored})
		}
	}
	ev = append(ev, m.timers(now)...)
	for hex, pf := range m.pending {
		if now.Sub(pf.lastSeen) >= LostAfter {
			delete(m.pending, hex)
		}
	}
	m.countInside(tracks, now)
	return ev
}

// rejudge looks at the pending flights again when the zone or the selection has changed: by
// their positions so far and by what is known about the aircraft now.
func (m *Machine) rejudge(p Params) {
	if area := p.area(); area != m.area {
		moved := area[0] != m.area[0] || area[1] != m.area[1]
		m.area = area
		for _, pf := range m.pending {
			pf.rezone(p, moved)
		}
	}
	if !reflect.DeepEqual(p.Selection, m.selection) {
		m.selection = p.Selection
		for _, pf := range m.pending {
			pf.selected = false
		}
	}
}

// rezone forms again what depends on the zone, and if the house has moved, all distances.
func (pf *pendingFlight) rezone(p Params, moved bool) {
	a := &pf.agg
	a.ph, a.in, a.inDone = outside, figures{}, 0
	a.pass.ZoneEnterTS, a.pass.ZoneLeaveTS = time.Time{}, time.Time{}
	if moved {
		a.all, a.pass.Levels = figures{}, LevelHeights{}
	}
	for i := range pf.samples {
		s := &pf.samples[i]
		s.DistM = geo.Haversine(p.HouseLat, p.HouseLon, s.Lat, s.Lon)
		s.InZone = p.contains(*s)
		if s.InZone {
			a.in.add(*s)
		}
		if moved {
			a.all.add(*s)
			if s.HeightM != nil {
				a.pass.Levels.Add(s.DistM, *s.HeightM)
			}
		}
		a.move(s.InZone, s.TS)
	}
}

// collect adds the new positions of an aircraft without open pass to its pending flight and
// starts a pass (with the whole flight so far) once a fresh position was in the zone and the
// aircraft was selected, or at once for an alert.
func (m *Machine) collect(t *tracker.Track, now time.Time, p Params, alert bool) (Event, bool) {
	if now.Sub(t.LastSeen) >= LostAfter {
		return Event{}, false
	}
	pf := m.pending[t.Hex]
	if pf == nil {
		pf = &pendingFlight{}
		m.pending[t.Hex] = pf
	}
	pf.lastSeen = t.LastSeen
	var cur Sample
	var in, has bool
	if t.Lat != nil && t.Lon != nil {
		cur, in = p.current(t)
		has = true
	}
	to := time.Time{}
	if has {
		to = cur.TS
	}
	ss := p.trailSamples(t, pf.lastTS, to)
	if has && (pf.lastTS.IsZero() || cur.TS.After(pf.lastTS)) {
		ss = append(ss, cur)
	}
	var fresh []Sample
	for _, s := range ss {
		if pf.lastTS.IsZero() || s.TS.After(pf.lastTS) {
			fresh = append(fresh, s)
			pf.lastTS = s.TS
		}
	}
	pf.agg.absorb(t, fresh) // key figures from all received samples
	pf.samples = append(pf.samples, pf.th.filter(fresh)...)
	// At most MaxHistory before now; older positions fall away.
	cut := now.Add(-MaxHistory)
	i := 0
	for i < len(pf.samples) && pf.samples[i].TS.Before(cut) {
		i++
	}
	pf.samples = pf.samples[i:] // append reallocates later and drops the cut part
	if has && t.PosFresh(now) {
		pf.agg.move(in, cur.TS)
	}
	pf.selected = pf.selected || p.selects(t)
	begin := pf.selected && pf.agg.ph != outside || alert && p.RadiusM > 0
	if !begin || len(pf.samples) == 0 {
		return Event{}, false
	}
	delete(m.pending, t.Hex)
	m.seq++
	a := &active{}
	*a = pf.agg
	a.pass.Key, a.pass.Hex = m.seq, t.Hex
	a.lastSeen, a.th = t.LastSeen, pf.th
	a.sum()
	if a.pass.FirstTS.Before(pf.samples[0].TS) {
		a.pass.FirstTS = pf.samples[0].TS // history older than MaxHistory fell away
	}
	m.active[t.Hex] = a
	return Event{Kind: Started, Pass: snapshot(a.pass), Samples: pf.samples}, true
}

// timers closes passes whose aircraft was not seen for LostAfter.
func (m *Machine) timers(now time.Time) []Event {
	var hexes []string
	for hex, a := range m.active {
		if now.Sub(a.lastSeen) >= LostAfter {
			hexes = append(hexes, hex)
		}
	}
	sort.Strings(hexes)
	var ev []Event
	for _, hex := range hexes {
		ev = append(ev, m.close(hex))
	}
	return ev
}

func (m *Machine) close(hex string) Event {
	a := m.active[hex]
	if a.ph == inZone {
		a.pass.ZoneLeaveTS = a.pass.LastTS // lost while inside: last known position
	}
	a.sum()
	a.pass.Closed = true
	delete(m.active, hex)
	return Event{Kind: Closed, Pass: snapshot(a.pass), Samples: a.th.flush()}
}

// CloseAll ends all open passes (service shutdown) and returns the Closed events.
// Pending positions are dropped.
func (m *Machine) CloseAll(now time.Time) []Event {
	var hexes []string
	for hex := range m.active {
		hexes = append(hexes, hex)
	}
	sort.Strings(hexes)
	var ev []Event
	for _, hex := range hexes {
		ev = append(ev, m.close(hex))
	}
	m.pending = map[string]*pendingFlight{}
	return ev
}
