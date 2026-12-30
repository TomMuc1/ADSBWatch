// Package clock notices that the clock of this computer was set (SPEC 3): the time of day then moves on by
// another amount than the clock of the system that only ever runs evenly.
package clock

import "time"

// Limit: smaller steps are the usual corrections by the time server.
const Limit = 60 * time.Second

var start = time.Now()

// Even returns what the evenly running clock showed at t; ok is false for a time that was not read from the
// clock (a recording, a test). Replaceable in tests.
var Even = func(t time.Time) (d time.Duration, ok bool) {
	return t.Sub(start), t != t.Round(0) // Round takes the reading of the even clock away
}

// Watch compares each time with the one before.
type Watch struct {
	last time.Time
	even time.Duration
	ok   bool
}

// Look returns by how much the clock was set since the last call, 0 for less than Limit. A time read before the
// last one comes back as the last one: it may be from before the clock was set.
func (w *Watch) Look(t time.Time) (now time.Time, step time.Duration) {
	even, ok := Even(t)
	if !ok {
		return t, 0
	}
	if w.ok {
		if even < w.even {
			return w.last, 0
		}
		step = t.Round(0).Sub(w.last.Round(0)) - (even - w.even)
	}
	w.last, w.even, w.ok = t, even, true
	if step <= Limit && step >= -Limit {
		step = 0
	}
	return t, step
}
