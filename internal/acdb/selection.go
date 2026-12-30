package acdb

import (
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/tracker"
)

// Aircraft joins a live aircraft with what is known about it: what the mission detection and
// the selection judge it by.
func (in Info) Aircraft(t *tracker.Track) selection.Aircraft {
	a := selection.Aircraft{Input: einsatz.Input{Hex: t.Hex, Callsign: t.Flight, Category: t.Category,
		Registration: in.Registration, Operator: in.Operator, Flags: in.MissionFlags()},
		Type: in.TypeCode, ICAODesc: in.ICAODesc, Emergency: t.IsEmergency()}
	if t.Squawk != "" {
		a.Squawks = []string{t.Squawk}
	}
	return a
}
