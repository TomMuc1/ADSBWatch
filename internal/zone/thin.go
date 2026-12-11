package zone

import (
	"math"
	"time"
)

// Thinning rule (SPEC 6): which received positions of a flight are stored. A sample is stored when,
// compared with the last stored sample of the same flight, one of these holds: the altitude of
// either is below ThinLowM; the altitude of either is unknown; the altitude changed by more than
// ThinDeltaM; the track changed by more than ThinTurnDeg (unknown counts as changed); at least
// ThinMaxGap passed. The first sample is always stored; the newest received one is handed over
// on closing (flush) when it was left out.
const (
	ThinLowM    = 3000.0
	ThinDeltaM  = 10.0
	ThinTurnDeg = 3.0
	ThinMaxGap  = 30 * time.Second
)

// thinner decides per flight which samples are stored. Key figures are computed from all samples
// before they reach it.
type thinner struct {
	last *Sample // last stored sample
	held *Sample // newest received sample when it was not stored
}

func (t *thinner) keep(s Sample) bool {
	l := t.last
	if l == nil {
		return true
	}
	if s.HeightM == nil || l.HeightM == nil {
		return true
	}
	if *s.HeightM < ThinLowM || *l.HeightM < ThinLowM || math.Abs(*s.HeightM-*l.HeightM) > ThinDeltaM {
		return true
	}
	if s.Track == nil || l.Track == nil {
		return true
	}
	d := math.Mod(math.Abs(*s.Track-*l.Track), 360)
	if d > 180 {
		d = 360 - d
	}
	return d > ThinTurnDeg || s.TS.Sub(l.TS) >= ThinMaxGap
}

// filter returns the samples to store (ascending time) and remembers the newest one if it was left out.
func (t *thinner) filter(in []Sample) []Sample {
	var out []Sample
	for i := range in {
		s := in[i]
		if t.keep(s) {
			out = append(out, s)
			c := s
			t.last, t.held = &c, nil
		} else {
			c := s
			t.held = &c
		}
	}
	return out
}

// flush returns the newest received sample if it was left out (at most one).
func (t *thinner) flush() []Sample {
	if t.held == nil {
		return nil
	}
	s := *t.held
	t.last, t.held = &s, nil
	return []Sample{s}
}
