// Package zone implements the storage-zone state machine (SPEC 6). It turns the live
// tracks into "passes" and the position samples that belong to them. It has no
// database dependency: the writer (phase 4c) persists the events it returns.
//
// A pass is the whole flight (K7-4): every position from the first to the last reception,
// as soon as the aircraft was in the storage zone once. Until then the positions are kept
// in memory (pending, at most MaxHistory). A flight ends after LostAfter without reception.
//
//	PENDING ──(in zone)──► IN_ZONE ──(not in zone)──► OUTSIDE ──(not seen for LostAfter)──► CLOSED
//	                           ▲                         │
//	                           └─────(in zone again)─────┘
package zone

import (
	"sort"
	"strings"
	"time"

	"adsbwatch/internal/config"
	"adsbwatch/internal/geo"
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
}

// ParamsFrom builds Params from the config; ok is false while the house is not fully set.
func ParamsFrom(c config.Config) (Params, bool) {
	if !c.HouseSet() {
		return Params{}, false
	}
	return Params{
		HouseLat: *c.House.Lat, HouseLon: *c.House.Lon,
		RadiusM: c.Zone.RadiusKm * 1000, HeightFromM: c.Zone.HeightFromM, HeightToM: c.Zone.HeightToM,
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

// Pass is the summary of one pass (columns of the passes table).
type Pass struct {
	Key           uint64 // in-memory identity, stable across Started/Updated/Closed
	Hex           string
	Callsign      string
	Category      string
	FirstTS       time.Time // first stored sample = first reception of the flight
	LastTS        time.Time // newest stored sample
	ZoneEnterTS   time.Time
	ZoneLeaveTS   time.Time // zero while inside the zone
	MinDistM      float64   // key figures only from positions inside the zone
	MinHeightM    *float64  // (search and statistics keep their meaning)
	MaxHeightM    *float64
	Emergency     bool
	Squawks       []string
	Sources       string // seen sources as text in fixed order: "ADS-B, MLAT, TIS-B"
	PositionCount int
	Closed        bool
}

// Kind is the type of an Event.
type Kind int

const (
	Started Kind = iota + 1 // new pass; Samples holds the flight so far up to the first position in the zone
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
	inZone   phase = iota + 1
	trailing       // outside the zone again; the pass stays open until the aircraft is lost
)

type active struct {
	pass     Pass
	ph       phase
	zoneN    int // samples inside the zone (key figures)
	lastSeen time.Time
	th       thinner // which received samples are stored
}

// pendingFlight collects the positions of an aircraft that has not been in the zone yet.
type pendingFlight struct {
	samples  []Sample // thinned, as they will be stored
	agg      active   // key figures of all received samples
	th       thinner
	lastTS   time.Time // newest sample
	lastSeen time.Time
}

// Machine holds the state of all passes. Tick must be called from a single goroutine.
type Machine struct {
	seq     uint64
	active  map[string]*active
	pending map[string]*pendingFlight
}

// New creates an empty Machine.
func New() *Machine {
	return &Machine{active: map[string]*active{}, pending: map[string]*pendingFlight{}}
}

// Open returns the number of passes currently open (in zone or outside again).
func (m *Machine) Open() int { return len(m.active) }

// InZone returns the number of aircraft currently in the storage zone: open passes
// that have not left it. Like Tick it belongs to the tick goroutine.
func (m *Machine) InZone() int {
	n := 0
	for _, a := range m.active {
		if a.ph == inZone {
			n++
		}
	}
	return n
}

// Pending returns the number of aircraft whose positions are kept before a zone entry.
func (m *Machine) Pending() int { return len(m.pending) }

func (p Params) sample(ts time.Time, lat, lon float64, geom, baro, gs, trk *float64, ground bool) (Sample, bool) {
	s := Sample{TS: ts, Lat: lat, Lon: lon, AltGeomFt: geom, AltBaroFt: baro, GSKt: gs, Track: trk}
	s.DistM = geo.Haversine(p.HouseLat, p.HouseLon, lat, lon)
	if h, src, ok := geo.FlightAltM(baro, geom, ground); ok {
		s.HeightM, s.HeightSrc = &h, src
	}
	// Radius 0 switches the storage zone off: nothing is in it, not even right above the house.
	in := p.RadiusM > 0 && s.HeightM != nil && s.DistM <= p.RadiusM && *s.HeightM >= p.HeightFromM && *s.HeightM <= p.HeightToM
	s.InZone = in
	return s, in
}

// current builds the sample of the newest position of t (with all fields that are only
// known for it) and reports whether it lies in the storage zone.
func (p Params) current(t *tracker.Track) (Sample, bool) {
	s, in := p.sample(t.PosTime, *t.Lat, *t.Lon, t.AltGeom, t.AltBaro, t.GS, t.Aircraft.Track, t.Ground)
	s.VRateFpm = t.BaroRate
	if s.VRateFpm == nil {
		s.VRateFpm = t.GeomRate
	}
	s.Squawk, s.RSSI = t.Squawk, t.RSSI
	switch {
	case t.MLAT:
		s.Src = "mlat"
	case t.TISB:
		s.Src = "tisb"
	default:
		s.Src = "adsb"
	}
	s.Emergency = isEmergency(t.Squawk, t.Emergency)
	return s, in
}

func isEmergency(squawk, emergency string) bool {
	return squawk == "7500" || squawk == "7600" || squawk == "7700" || (emergency != "" && emergency != "none")
}

// trailSamples converts ring-buffer points with from < TS < to (exclusive bounds, zero
// time = open) to samples.
func (p Params) trailSamples(t *tracker.Track, from, to time.Time) []Sample {
	var out []Sample
	for _, pt := range t.Trail {
		if (!from.IsZero() && !pt.TS.After(from)) || (!to.IsZero() && !pt.TS.Before(to)) {
			continue
		}
		s, _ := p.sample(pt.TS, pt.Lat, pt.Lon, pt.AltGeom, pt.AltBaro, pt.GS, pt.Track, false)
		out = append(out, s)
	}
	return out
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
		if s.InZone {
			if a.zoneN == 0 || s.DistM < p.MinDistM {
				p.MinDistM = s.DistM
			}
			a.zoneN++
			if s.HeightM != nil {
				if p.MinHeightM == nil || *s.HeightM < *p.MinHeightM {
					v := *s.HeightM
					p.MinHeightM = &v
				}
				if p.MaxHeightM == nil || *s.HeightM > *p.MaxHeightM {
					v := *s.HeightM
					p.MaxHeightM = &v
				}
			}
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
		p.PositionCount++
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
	for _, f := range []**float64{&p.MinHeightM, &p.MaxHeightM} {
		if *f != nil {
			v := **f
			*f = &v
		}
	}
	return p
}

// Tick evaluates all tracks at server time now and returns the events to persist.
func (m *Machine) Tick(tracks []tracker.Track, now time.Time, p Params) []Event {
	var ev []Event
	for i := range tracks {
		t := &tracks[i]
		a := m.active[t.Hex]
		if a == nil {
			if e, ok := m.collect(t, now, p); ok {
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
		switch {
		case in && a.ph == trailing:
			a.ph = inZone
			a.pass.ZoneLeaveTS = time.Time{}
		case !in && a.ph == inZone:
			a.ph = trailing
			a.pass.ZoneLeaveTS = cur.TS
		}
		// The whole flight is stored, also after leaving the zone.
		ss := p.trailSamples(t, a.pass.LastTS, cur.TS)
		if cur.TS.After(a.pass.LastTS) {
			ss = append(ss, cur)
		}
		a.absorb(t, ss)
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
	return ev
}

// collect adds the new positions of an aircraft without open pass to its pending flight and
// starts a pass (with the whole flight so far) once a fresh position lies in the zone.
func (m *Machine) collect(t *tracker.Track, now time.Time, p Params) (Event, bool) {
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
	if !has || !in || !t.PosFresh(now) {
		return Event{}, false
	}
	delete(m.pending, t.Hex)
	m.seq++
	a := &active{}
	*a = pf.agg
	a.pass.Key, a.pass.Hex, a.pass.ZoneEnterTS = m.seq, t.Hex, cur.TS
	a.ph, a.lastSeen, a.th = inZone, t.LastSeen, pf.th
	if len(pf.samples) > 0 && a.pass.FirstTS.Before(pf.samples[0].TS) {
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
	if a.pass.ZoneLeaveTS.IsZero() {
		a.pass.ZoneLeaveTS = a.pass.LastTS // lost while inside: last known position
	}
	a.pass.Closed = true
	delete(m.active, hex)
	return Event{Kind: Closed, Pass: snapshot(a.pass), Samples: a.th.flush()}
}

// CloseAll ends all open passes (service shutdown) and returns the Closed events.
// Pending positions of aircraft that never entered the zone are dropped.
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
