package metrics

import (
	"time"

	"adsbwatch/internal/geo"
)

// A position counts for the range only if it fits to the one before.
const (
	// MaxRangeM is the largest distance from the antenna that counts as a range.
	MaxRangeM     = 740_000.0
	maxPrevAge    = 60 * time.Second
	maxSpeedMS    = 500.0
	speedMarginM  = 2000.0
	samePosWithin = time.Second // the same position reported again
)

type position struct {
	lat, lon float64
	ts       time.Time
	ok       bool // fits to the position before
}

// Plausibility decides whether a position of an aircraft can follow the one
// before (SPEC 3): it must be at most maxPrevAge newer and reachable at
// maxSpeedMS. A single position never counts. It is not safe for concurrent use.
type Plausibility struct {
	last map[string]position // by hex
}

// NewPlausibility creates an empty Plausibility.
func NewPlausibility() *Plausibility { return &Plausibility{last: map[string]position{}} }

// Check remembers the position of hex taken at ts and reports whether it can
// follow the one before. The same position reported again within a second gets
// the answer of the first time.
func (p *Plausibility) Check(hex string, lat, lon float64, ts time.Time) bool {
	prev, known := p.last[hex]
	q := position{lat: lat, lon: lon, ts: ts}
	dt := q.ts.Sub(prev.ts)
	if known && q.lat == prev.lat && q.lon == prev.lon && dt > -samePosWithin && dt < samePosWithin {
		return prev.ok
	}
	q.ok = known && dt > 0 && dt <= maxPrevAge &&
		geo.Haversine(prev.lat, prev.lon, q.lat, q.lon) <= maxSpeedMS*dt.Seconds()+speedMarginM
	p.last[hex] = q
	return q.ok
}

// Forget drops the positions that are too old (or too new) at now to be
// followed by another.
func (p *Plausibility) Forget(now time.Time) {
	for hex, q := range p.last {
		if age := now.Sub(q.ts); age > maxPrevAge || age < -maxPrevAge {
			delete(p.last, hex)
		}
	}
}
