// Package adsb parses dump1090-fa and readsb aircraft.json robustly (SPEC section 3):
// every field is optional and a field of unexpected type is ignored instead
// of failing the whole document.
package adsb

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
)

// Aircraft is one entry of aircraft.json. Optional numbers are pointers.
type Aircraft struct {
	Hex       string
	Flight    string // trimmed
	AltBaro   *float64
	Ground    bool // alt_baro == "ground"
	AltGeom   *float64
	GS        *float64 // ground speed, kt
	Track     *float64
	BaroRate  *float64 // ft/min
	GeomRate  *float64
	Squawk    string
	Emergency string
	Category  string
	Lat, Lon  *float64
	Seen      *float64 // s since last message
	SeenPos   *float64 // s since last position
	RSSI      *float64
	Messages  int64 // messages received from the aircraft since the decoder began tracking it
	MLAT      bool  // any field derived from MLAT
	TISB      bool  // any field derived from TIS-B
	MLATPos   bool  // the position is derived from MLAT ("lat" in "mlat")
	TISBPos   bool  // the position is derived from TIS-B ("lat" in "tisb")

	// Aircraft database fields, only sent by readsb running with a database.
	Registration string // "r"
	TypeCode     string // "t", e.g. "A320"
	TypeDesc     string // "desc"
	Operator     string // "ownOp"
	DBFlags      *int   // "dbFlags" bit field: 1 military, 2 interesting
}

// Decoder families reported in Snapshot.Source.
const (
	SourceDump1090 = "dump1090-fa" // also anything without readsb features
	SourceReadsb   = "readsb"
)

// readsbKeys are entry keys that dump1090-fa never sends.
var readsbKeys = []string{"r", "t", "dbFlags", "lastPosition", "rr_lat"}

// HasPos reports whether the aircraft carries a position.
func (a *Aircraft) HasPos() bool { return a.Lat != nil && a.Lon != nil }

// Snapshot is one parsed aircraft.json.
type Snapshot struct {
	Now      float64 // receiver time, unix seconds
	Messages int64
	Aircraft []Aircraft
	Source   string // SourceReadsb if any entry has a readsb-only key
}

func num(m map[string]json.RawMessage, k string) *float64 {
	raw, ok := m[k]
	if !ok || string(raw) == "null" {
		return nil
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return &f
}

func str(m map[string]json.RawMessage, k string) string {
	var s string
	if raw, ok := m[k]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return strings.TrimSpace(s)
}

func nonEmptyList(m map[string]json.RawMessage, k string) bool {
	return len(list(m, k)) > 0
}

func list(m map[string]json.RawMessage, k string) []string {
	var l []string
	if raw, ok := m[k]; ok && json.Unmarshal(raw, &l) == nil {
		return l
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// Longest texts of an aircraft that are kept, in characters.
const (
	maxCode = 16  // callsign, registration, type and other codes
	maxText = 100 // names of types and operators
)

func short(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max]))
	}
	return s
}

// validHex accepts six hex digits, with "~" before an address that is not from ICAO.
func validHex(s string) bool {
	s = strings.TrimPrefix(s, "~")
	return len(s) == 6 && strings.Trim(s, "0123456789abcdef") == ""
}

// ErrNoAircraft: the document has no list of aircraft, so it comes from something else than a receiver.
var ErrNoAircraft = errors.New("no list of aircraft")

// Parse decodes an aircraft.json document. Entries without a valid hex code are dropped.
func Parse(data []byte) (*Snapshot, error) {
	var doc struct {
		Now      float64         `json:"now"`
		Messages int64           `json:"messages"`
		Aircraft json.RawMessage `json:"aircraft"`
	}
	var other *json.UnmarshalTypeError
	if err := json.Unmarshal(data, &doc); err != nil && !errors.As(err, &other) {
		return nil, err
	}
	var entries []json.RawMessage // null: none are received
	if doc.Aircraft == nil || json.Unmarshal(doc.Aircraft, &entries) != nil {
		return nil, ErrNoAircraft
	}
	s := &Snapshot{Now: doc.Now, Messages: doc.Messages, Source: SourceDump1090}
	for _, raw := range entries {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		for _, k := range readsbKeys {
			if _, ok := m[k]; ok {
				s.Source = SourceReadsb
				break
			}
		}
		// Only lat/lon count as a position. readsb's lastPosition (outdated) and
		// rr_lat/rr_lon (rough range estimate) are deliberately ignored.
		a := Aircraft{
			Hex:       strings.ToLower(str(m, "hex")),
			Flight:    short(str(m, "flight"), maxCode),
			AltBaro:   num(m, "alt_baro"),
			AltGeom:   num(m, "alt_geom"),
			GS:        num(m, "gs"),
			Track:     num(m, "track"),
			BaroRate:  num(m, "baro_rate"),
			GeomRate:  num(m, "geom_rate"),
			Squawk:    short(str(m, "squawk"), maxCode),
			Emergency: short(str(m, "emergency"), maxCode),
			Category:  short(str(m, "category"), maxCode),
			Lat:       num(m, "lat"),
			Lon:       num(m, "lon"),
			Seen:      num(m, "seen"),
			SeenPos:   num(m, "seen_pos"),
			RSSI:      num(m, "rssi"),
			MLAT:      nonEmptyList(m, "mlat"),
			TISB:      nonEmptyList(m, "tisb"),
			MLATPos:   contains(list(m, "mlat"), "lat"),
			TISBPos:   contains(list(m, "tisb"), "lat"),

			Registration: short(str(m, "r"), maxCode),
			TypeCode:     short(str(m, "t"), maxCode),
			TypeDesc:     short(str(m, "desc"), maxText),
			Operator:     short(str(m, "ownOp"), maxText),
		}
		if f := num(m, "dbFlags"); f != nil {
			n := int(*f)
			a.DBFlags = &n
		}
		if !validHex(a.Hex) {
			continue
		}
		if f := num(m, "messages"); f != nil && *f > 0 {
			a.Messages = int64(*f)
		}
		if string(m["alt_baro"]) == `"ground"` {
			a.Ground = true
		}
		if a.Lat == nil || a.Lon == nil || math.Abs(*a.Lat) > 90 || math.Abs(*a.Lon) > 180 {
			a.Lat, a.Lon = nil, nil
		}
		s.Aircraft = append(s.Aircraft, a)
	}
	return s, nil
}
