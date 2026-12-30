// Package selection decides whether an aircraft is one of those the user has named: by entries
// that are compared with the hex code, callsign, registration and type, and by kind (SPEC 6, 7).
package selection

import (
	"regexp"
	"strings"

	"adsbwatch/internal/einsatz"
)

// Selection is what the storage zone is limited to; any one hit is enough. The zero value
// selects every aircraft.
type Selection struct {
	Only      []string `json:"only"`           // entries, see Match
	Mil       bool     `json:"only_mil"`       // military, uncertain ones included
	Gov       bool     `json:"only_gov"`       // authorities, uncertain ones included
	Heli      bool     `json:"only_heli"`      // helicopters
	Emergency bool     `json:"only_emergency"` // tracker.Track.IsEmergency
}

// Aircraft is what an aircraft is judged by. Unknown fields are empty.
type Aircraft struct {
	einsatz.Input
	Type      string // ICAO type code, e.g. "EC35"
	ICAODesc  string // e.g. "H2T" (helicopter, 2 engines, turbine)
	Emergency bool
}

// SelectsAll reports whether nothing is chosen.
func (s Selection) SelectsAll() bool {
	return len(s.Only) == 0 && !s.Mil && !s.Gov && !s.Heli && !s.Emergency
}

// Selects reports whether a is selected.
func (s Selection) Selects(a Aircraft) bool {
	if s.SelectsAll() || s.Emergency && a.Emergency || s.Heli && a.helicopter() ||
		Match(s.Only, a.Hex, a.Callsign, a.Registration, a.Type) {
		return true
	}
	if !s.Mil && !s.Gov {
		return false
	}
	switch code, _ := einsatz.Classify(a.Input); code {
	case einsatz.Mil, einsatz.MilMaybe:
		return s.Mil
	case einsatz.Gov, einsatz.GovMaybe:
		return s.Gov
	}
	return false
}

func (a Aircraft) helicopter() bool {
	return strings.EqualFold(a.Category, "A7") || strings.HasPrefix(strings.ToUpper(a.ICAODesc), "H")
}

// Letters, digits, "-", "+" (German military registrations: 54+01) and "*", at most 16
// characters, at least one letter or digit.
var entryRe = regexp.MustCompile(`^[A-Za-z0-9*+-]{1,16}$`)

// Valid reports whether e can be an entry.
func Valid(e string) bool {
	return entryRe.MatchString(e) && strings.Trim(e, "*+-") != ""
}

// Match reports whether one of the entries fits the hex code, callsign, registration or type
// of an aircraft. "*" in an entry stands for any text; upper and lower case are the same, and
// hyphens in the registration do not count. An unknown (empty) value never fits.
func Match(entries []string, hex, callsign, registration, typ string) bool {
	if len(entries) == 0 {
		return false
	}
	hex, callsign, typ = normal(hex), normal(callsign), normal(typ)
	registration = noHyphens(normal(registration))
	for _, e := range entries {
		e = normal(e)
		if glob(e, hex) || glob(e, callsign) || glob(e, typ) || glob(noHyphens(e), registration) {
			return true
		}
	}
	return false
}

func normal(s string) string    { return strings.ToUpper(strings.TrimSpace(s)) }
func noHyphens(s string) string { return strings.ReplaceAll(s, "-", "") }

// glob matches s against a pattern where "*" stands for any text. It runs for every waiting
// flight each second and does not allocate.
func glob(pattern, s string) bool {
	if s == "" {
		return false
	}
	star := strings.IndexByte(pattern, '*')
	if star < 0 {
		return pattern == s
	}
	if !strings.HasPrefix(s, pattern[:star]) {
		return false
	}
	s, pattern = s[star:], pattern[star+1:]
	for {
		if star = strings.IndexByte(pattern, '*'); star < 0 {
			return strings.HasSuffix(s, pattern)
		}
		i := strings.Index(s, pattern[:star])
		if i < 0 {
			return false
		}
		s, pattern = s[i+star:], pattern[star+1:]
	}
}
