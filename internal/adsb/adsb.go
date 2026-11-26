// Package adsb parses dump1090-fa aircraft.json robustly (SPEC section 3):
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
}

// HasPos reports whether the aircraft carries a position.
func (a *Aircraft) HasPos() bool { return a.Lat != nil && a.Lon != nil }

// Snapshot is one parsed aircraft.json.
type Snapshot struct {
	Now      float64 // receiver time, unix seconds
	Messages int64
	Aircraft []Aircraft
}

func num(m map[string]json.RawMessage, k string) *float64 {
	raw, ok := m[k]
	if !ok {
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
	var l []string
	if raw, ok := m[k]; ok && json.Unmarshal(raw, &l) == nil {
		return len(l) > 0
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
	s := &Snapshot{Now: doc.Now, Messages: doc.Messages}
	for _, raw := range doc.Aircraft {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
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
