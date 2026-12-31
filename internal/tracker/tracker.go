// Package tracker keeps the live state of all aircraft in memory, including a
// ring buffer of recent positions per aircraft (SPEC sections 2 and 11).
package tracker

import (
	"math"
	"sort"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/clock"
	"adsbwatch/internal/geo"
)

const (
	// PosStaleAfter: positions older than this are considered stale (SPEC 3).
	PosStaleAfter = 15 * time.Second

	// EmergencySquawkAfter: a squawk of 7500, 7600 or 7700 counts as emergency only after it has
	// been sent without interruption for this long (SPEC 6).
	EmergencySquawkAfter = 30 * time.Second

	// HistStep and HistMax bound the compact per-aircraft history shown as the
	// track of the selected aircraft: at most one point per HistStep, nothing
	// older than HistMax. Memory is about 24 bytes per point, so 300 aircraft
	// tracked for one hour need about 5 MB.
	HistStep = 5 * time.Second
	HistMax  = 4 * time.Hour
	// HistKeep: an aircraft heard again within this time is on the same flight (SPEC 6), its history goes on.
	HistKeep = 5 * time.Minute
)

// Config limits memory use and defines expiry.
type Config struct {
	Expire      time.Duration // remove aircraft after this long without a message (default 60s)
	RingSeconds int           // seconds of position history kept per aircraft (default 120)
	MaxAircraft int           // hard cap (default 2000)
}

func (c *Config) defaults() {
	if c.Expire <= 0 {
		c.Expire = 60 * time.Second
	}
	if c.RingSeconds <= 0 {
		c.RingSeconds = 120
	}
	if c.MaxAircraft <= 0 {
		c.MaxAircraft = 2000
	}
}

// Point is one stored position sample.
type Point struct {
	TS      time.Time
	Lat     float64
	Lon     float64
	AltBaro *float64 // ft
	AltGeom *float64 // ft
	GS      *float64 // kt
	Track   *float64
	Src     string // "adsb", "mlat" or "tisb"
	Ground  bool
}

// HistPoint is one sample of the compact history.
type HistPoint struct {
	TS       int64 // Unix seconds
	Lat, Lon float32
	AltM     float32 // flight altitude, only valid if HasAlt
	HasAlt   bool    // false on the ground or without altitude
}

// Track is the live state of one aircraft. Values returned by the Tracker are
// copies and safe to use without locking.
type Track struct {
	adsb.Aircraft
	LastSeen time.Time // server time of last message (receive time - seen)
	PosTime  time.Time // server time of last position; zero if none
	Trail    []Point   // oldest first

	hist []HistPoint // oldest first; not part of copies, see History

	baroF, geomF altFilter // outlier filters, not exposed

	// emergency squawk marker: since when it is sent without interruption (zero = none),
	// the time of the last update, and the duration so far
	sqSince, sqTick time.Time
	sqFor           time.Duration
}

// IsEmergency is the one emergency rule for alerts, passes, search and live detail (SPEC 6):
// the receiver's emergency status counts at once, a squawk of 7500/7600/7700 only after
// EmergencySquawkAfter of uninterrupted sending.
func (tr *Track) IsEmergency() bool {
	return adsb.EmergencyStatus(tr.Emergency) || (adsb.EmergencySquawk(tr.Squawk) && tr.sqFor >= EmergencySquawkAfter)
}

const (
	// maxVertSpeedMS: altitude changes faster than this are treated as corrupt values.
	maxVertSpeedMS = 100.0
	// maxAltRejects: after this many rejected values in a row the new value becomes the base.
	maxAltRejects = 3
)

// altFilter drops single corrupt altitude values (jump filter).
type altFilter struct {
	last    float64 // ft, last accepted
	ts      time.Time
	ok      bool
	rejects int
}

// apply returns v if plausible, otherwise nil. nil input leaves the state untouched.
func (f *altFilter) apply(v *float64, now time.Time) *float64 {
	if v == nil {
		return nil
	}
	if f.ok {
		dt := now.Sub(f.ts).Seconds()
		if dt < 1 {
			dt = 1
		}
		if math.Abs(*v-f.last)*0.3048 > maxVertSpeedMS*dt {
			f.rejects++
			if f.rejects < maxAltRejects {
				return nil
			}
		}
	}
	f.last, f.ts, f.ok, f.rejects = *v, now, true, 0
	return v
}

// Source is where the current position comes from: "adsb", "mlat" or "tisb".
func (t *Track) Source() string {
	switch {
	case t.MLATPos:
		return "mlat"
	case t.TISBPos:
		return "tisb"
	}
	return "adsb"
}

// PosFresh reports whether the position exists and is not stale at time now.
func (t *Track) PosFresh(now time.Time) bool {
	return t.HasPos() && !t.PosTime.IsZero() && now.Sub(t.PosTime) <= PosStaleAfter
}

// oldHist is the history of an aircraft that is not followed any more.
type oldHist struct {
	pts  []HistPoint
	seen time.Time // its last message
}

// Tracker is safe for concurrent use.
type Tracker struct {
	mu    sync.RWMutex
	cfg   Config
	m     map[string]*Track
	watch clock.Watch
	hists map[string]oldHist // of the aircraft gone for less than HistKeep, for their next track
}

// New creates a Tracker.
func New(cfg Config) *Tracker {
	cfg.defaults()
	return &Tracker{cfg: cfg, m: make(map[string]*Track), hists: map[string]oldHist{}}
}

// See notes the time; Update does so, too. If the clock was set, the tracks belong to another time: they start
// anew with the next poll, only the history that is shown goes on.
func (t *Tracker) See(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.see(now)
}

func (t *Tracker) see(now time.Time) time.Time {
	now, step := t.watch.Look(now)
	if step == 0 {
		return now
	}
	for hex, tr := range t.m {
		t.hists[hex] = oldHist{tr.hist, tr.LastSeen}
	}
	for hex, h := range t.hists {
		for i := range h.pts {
			h.pts[i].TS += int64(step / time.Second)
		}
		h.seen = h.seen.Add(step)
		t.hists[hex] = h
	}
	t.m = map[string]*Track{}
	return now
}

func secs(f *float64) time.Duration {
	if f == nil || *f < 0 {
		return 0
	}
	return time.Duration(*f * float64(time.Second))
}

// Update merges a snapshot received at recv (server clock) and expires old aircraft.
func (t *Tracker) Update(s *adsb.Snapshot, recv time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	recv = t.see(recv)
	for _, a := range s.Aircraft {
		tr := t.m[a.Hex]
		if tr == nil {
			tr = &Track{hist: t.hists[a.Hex].pts}
			t.m[a.Hex] = tr
			delete(t.hists, a.Hex)
		}
		a.AltBaro = tr.baroF.apply(a.AltBaro, recv)
		a.AltGeom = tr.geomF.apply(a.AltGeom, recv)
		if a.Flight == "" { // sent seldom: it stays as long as the aircraft is followed
			a.Flight = tr.Flight
		}
		tr.Aircraft = a
		tr.LastSeen = recv.Add(-secs(a.Seen))
		tr.sqTick = recv
		if adsb.EmergencySquawk(a.Squawk) {
			if tr.sqSince.IsZero() {
				tr.sqSince = recv
			}
			tr.sqFor = recv.Sub(tr.sqSince)
		} else {
			tr.sqSince, tr.sqFor = time.Time{}, 0
		}
		if !a.HasPos() {
			// keep the last known position time only while the aircraft still reports one
			tr.PosTime = time.Time{}
			continue
		}
		pt := recv.Add(-secs(a.SeenPos))
		tr.PosTime = pt
		if n := len(tr.Trail); n > 0 {
			last := tr.Trail[n-1]
			since, moved := pt.Sub(last.TS).Seconds(), *a.Lat != last.Lat || *a.Lon != last.Lon
			if !moved && math.Abs(since) <= adsb.PosTolerance {
				tr.PosTime = last.TS // the same position, its time only wobbles
				continue
			}
			if since <= 0 || !adsb.IsNewPosition(since, moved) {
				continue // time going backwards
			}
		}
		tr.Trail = append(tr.Trail, Point{TS: pt, Lat: *a.Lat, Lon: *a.Lon,
			AltBaro: a.AltBaro, AltGeom: a.AltGeom, GS: a.GS, Track: a.Track, Src: tr.Source(), Ground: a.Ground})
		// trim to ring window
		cut := pt.Add(-time.Duration(t.cfg.RingSeconds) * time.Second)
		i := 0
		for i < len(tr.Trail) && tr.Trail[i].TS.Before(cut) {
			i++
		}
		if i > 0 {
			tr.Trail = append(tr.Trail[:0:0], tr.Trail[i:]...)
		}
		tr.addHist(pt, &a)
	}
	for _, tr := range t.m {
		if !tr.sqTick.Equal(recv) { // not in this snapshot: the squawk run is interrupted
			tr.sqSince, tr.sqFor = time.Time{}, 0
		}
	}
	t.expireLocked(recv)
	t.capLocked()
}

// addHist appends the current position of a to the compact history.
func (tr *Track) addHist(pt time.Time, a *adsb.Aircraft) {
	ts := pt.Unix()
	if n := len(tr.hist); n > 0 && ts-tr.hist[n-1].TS < int64(HistStep/time.Second) {
		return
	}
	h := HistPoint{TS: ts, Lat: float32(*a.Lat), Lon: float32(*a.Lon)}
	if m, src, ok := geo.FlightAltM(a.AltBaro, a.AltGeom, a.Ground); ok && src != geo.SourceGround {
		h.AltM, h.HasAlt = float32(m), true
	}
	tr.hist = append(tr.hist, h)
	cut := ts - int64(HistMax/time.Second)
	i := 0
	for i < len(tr.hist) && tr.hist[i].TS < cut {
		i++
	}
	if i > 0 {
		tr.hist = append(tr.hist[:0:0], tr.hist[i:]...)
	}
}

// Expire drops the aircraft not received any more, as Update does with every poll: while the receiver is offline
// there is none.
func (t *Tracker) Expire(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(now)
}

func (t *Tracker) expireLocked(now time.Time) {
	for hex, tr := range t.m {
		if now.Sub(tr.LastSeen) > t.cfg.Expire {
			delete(t.m, hex)
			if len(tr.hist) > 0 && len(t.hists) < t.cfg.MaxAircraft {
				t.hists[hex] = oldHist{tr.hist, tr.LastSeen}
			}
		}
	}
	for hex, h := range t.hists {
		if now.Sub(h.seen) >= HistKeep {
			delete(t.hists, hex)
		}
	}
}

func (t *Tracker) capLocked() {
	if len(t.m) <= t.cfg.MaxAircraft {
		return
	}
	all := make([]*Track, 0, len(t.m))
	for _, tr := range t.m {
		all = append(all, tr)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].LastSeen.Before(all[j].LastSeen) })
	for _, tr := range all[:len(all)-t.cfg.MaxAircraft] {
		delete(t.m, tr.Hex)
	}
}

func (tr *Track) clone() Track {
	c := *tr
	c.Trail = append([]Point(nil), tr.Trail...)
	c.hist = nil
	return c
}

// All returns copies of all tracks sorted by hex.
func (t *Tracker) All() []Track {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Track, 0, len(t.m))
	for _, tr := range t.m {
		out = append(out, tr.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hex < out[j].Hex })
	return out
}

// Live is All without the trails, for the pages: they ask every second and do not need them.
func (t *Tracker) Live() []Track {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Track, 0, len(t.m))
	for _, tr := range t.m {
		c := *tr
		c.Trail, c.hist = nil, nil
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hex < out[j].Hex })
	return out
}

// Get returns a copy of one track.
func (t *Tracker) Get(hex string) (Track, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tr, ok := t.m[hex]
	if !ok {
		return Track{}, false
	}
	return tr.clone(), true
}

// History returns a copy of the compact history of one aircraft, oldest first.
// ok is false if the aircraft is unknown.
func (t *Tracker) History(hex string) (pts []HistPoint, ok bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tr, ok := t.m[hex]
	if !ok {
		return nil, false
	}
	return append([]HistPoint(nil), tr.hist...), true
}
