// Package tracker keeps the live state of all aircraft in memory, including a
// ring buffer of recent positions per aircraft (SPEC sections 2 and 11).
package tracker

import (
	"math"
	"sort"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/geo"
)

const (
	// PosStaleAfter: positions older than this are considered stale (SPEC 3).
	PosStaleAfter = 15 * time.Second

	// HistStep and HistMax bound the compact per-aircraft history shown as the
	// track of the selected aircraft: at most one point per HistStep, nothing
	// older than HistMax. Memory is about 24 bytes per point, so 300 aircraft
	// tracked for one hour need about 5 MB.
	HistStep = 5 * time.Second
	HistMax  = 4 * time.Hour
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

// PosFresh reports whether the position exists and is not stale at time now.
func (t *Track) PosFresh(now time.Time) bool {
	return t.HasPos() && !t.PosTime.IsZero() && now.Sub(t.PosTime) <= PosStaleAfter
}

// Tracker is safe for concurrent use.
type Tracker struct {
	mu  sync.RWMutex
	cfg Config
	m   map[string]*Track
}

// New creates a Tracker.
func New(cfg Config) *Tracker {
	cfg.defaults()
	return &Tracker{cfg: cfg, m: make(map[string]*Track)}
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
	for _, a := range s.Aircraft {
		tr := t.m[a.Hex]
		if tr == nil {
			tr = &Track{}
			t.m[a.Hex] = tr
		}
		a.AltBaro = tr.baroF.apply(a.AltBaro, recv)
		a.AltGeom = tr.geomF.apply(a.AltGeom, recv)
		tr.Aircraft = a
		tr.LastSeen = recv.Add(-secs(a.Seen))
		if !a.HasPos() {
			// keep the last known position time only while the aircraft still reports one
			tr.PosTime = time.Time{}
			continue
		}
		pt := recv.Add(-secs(a.SeenPos))
		tr.PosTime = pt
		// drop duplicates: same position timestamp (SPEC 6) or time going backwards
		if n := len(tr.Trail); n > 0 && !pt.After(tr.Trail[n-1].TS) {
			continue
		}
		tr.Trail = append(tr.Trail, Point{TS: pt, Lat: *a.Lat, Lon: *a.Lon,
			AltBaro: a.AltBaro, AltGeom: a.AltGeom, GS: a.GS, Track: a.Track})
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

func (t *Tracker) expireLocked(now time.Time) {
	for hex, tr := range t.m {
		if now.Sub(tr.LastSeen) > t.cfg.Expire {
			delete(t.m, hex)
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

// Len returns the number of tracked aircraft.
func (t *Tracker) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.m)
}
