// Package units formats values with units for texts built in Go (alarm mails).
// Inputs are always metric.
// Unit symbols are international and not translated.
package units

import (
	"fmt"
	"math"
	"strings"
)

// The unit systems. Metric is the default.
const (
	Metric   = "metric"
	Imperial = "imperial"
	Aviation = "aviation"
)

// Valid reports whether system is a known unit system.
func Valid(system string) bool {
	return system == Metric || system == Imperial || system == Aviation
}

type unit struct {
	sym    string
	size   float64 // size of one unit in the metric base unit
	digits int
}

const (
	foot         = 0.3048
	mile         = 1.609344
	nauticalMile = 1.852
	footPerMin   = foot / 60
)

// systems: the metric base units are km (dist), m (alt), km/h (speed) and m/s (vrate).
// static/units.js holds the same table for the web interface.
var systems = map[string]map[string]unit{
	Metric:   {"dist": {"km", 1, 1}, "alt": {"m", 1, 0}, "speed": {"km/h", 1, 0}, "vrate": {"m/s", 1, 1}},
	Imperial: {"dist": {"mi", mile, 1}, "alt": {"ft", foot, 0}, "speed": {"mph", mile, 0}, "vrate": {"ft/min", footPerMin, 0}},
	Aviation: {"dist": {"NM", nauticalMile, 1}, "alt": {"ft", foot, 0}, "speed": {"kt", nauticalMile, 0}, "vrate": {"ft/min", footPerMin, 0}},
}

func lookup(system, kind string) unit {
	if !Valid(system) {
		system = Metric
	}
	return systems[system][kind]
}

// Sym returns the unit symbol of a kind; an unknown system counts as metric.
func Sym(system, kind string) string { return lookup(system, kind).sym }

// Size returns the size of one unit of a kind in the metric base unit (see systems).
func Size(system, kind string) float64 { return lookup(system, kind).size }

// Format converts the metric value v and returns it with its unit; decimal and thousands are the
// separators.
func Format(system, kind string, v float64, decimal, thousands string) string {
	u := lookup(system, kind)
	whole, frac, _ := strings.Cut(fmt.Sprintf("%.*f", u.digits, math.Abs(v)/u.size), ".")
	s := Group(whole, thousands)
	if frac != "" {
		s += decimal + frac
	}
	if v < 0 && strings.Trim(whole+frac, "0") != "" {
		s = "-" + s
	}
	return s + " " + u.sym
}

// Group puts sep between groups of three digits.
func Group(digits, sep string) string {
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(c)
	}
	return b.String()
}
