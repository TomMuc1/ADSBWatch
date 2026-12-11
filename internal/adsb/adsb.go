// Package adsb parses dump1090-fa and readsb aircraft.json robustly (SPEC section 3):
// every field is optional and a field of unexpected type is ignored instead
// of failing the whole document.
package adsb

import (
	"encoding/json"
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
	MLAT      bool // any field derived from MLAT
	TISB      bool // any field derived from TIS-B
	MLATPos   bool // the position is derived from MLAT ("lat" in "mlat")
	TISBPos   bool // the position is derived from TIS-B ("lat" in "tisb")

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

// Parse decodes an aircraft.json document. Entries without a hex code are dropped.
func Parse(data []byte) (*Snapshot, error) {
	var doc struct {
		Now      float64           `json:"now"`
		Messages int64             `json:"messages"`
		Aircraft []json.RawMessage `json:"aircraft"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	s := &Snapshot{Now: doc.Now, Messages: doc.Messages, Source: SourceDump1090}
	for _, raw := range doc.Aircraft {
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
			Flight:    str(m, "flight"),
			AltBaro:   num(m, "alt_baro"),
			AltGeom:   num(m, "alt_geom"),
			GS:        num(m, "gs"),
			Track:     num(m, "track"),
			BaroRate:  num(m, "baro_rate"),
			GeomRate:  num(m, "geom_rate"),
			Squawk:    str(m, "squawk"),
			Emergency: str(m, "emergency"),
			Category:  str(m, "category"),
			Lat:       num(m, "lat"),
			Lon:       num(m, "lon"),
			Seen:      num(m, "seen"),
			SeenPos:   num(m, "seen_pos"),
			RSSI:      num(m, "rssi"),
			MLAT:      nonEmptyList(m, "mlat"),
			TISB:      nonEmptyList(m, "tisb"),
			MLATPos:   contains(list(m, "mlat"), "lat"),
			TISBPos:   contains(list(m, "tisb"), "lat"),

			Registration: str(m, "r"),
			TypeCode:     str(m, "t"),
			TypeDesc:     str(m, "desc"),
			Operator:     str(m, "ownOp"),
		}
		if f := num(m, "dbFlags"); f != nil {
			n := int(*f)
			a.DBFlags = &n
		}
		if a.Hex == "" {
			continue
		}
		if string(m["alt_baro"]) == `"ground"` {
			a.Ground = true
		}
		if a.Lat == nil || a.Lon == nil {
			a.Lat, a.Lon = nil, nil
		}
		s.Aircraft = append(s.Aircraft, a)
	}
	return s, nil
}
