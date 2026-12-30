package record

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AnonymizeStart is the receive time of the first entry of an anonymized recording.
var AnonymizeStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// AnonymizeOptions configure Anonymize.
type AnonymizeOptions struct {
	Duration             time.Duration // keep only the first part, 0 = everything
	CenterLat, CenterLon float64       // new mean of all positions
	RadiusKm             float64       // drop aircraft farther from the center, 0 = keep all
}

// keptFields are the aircraft fields the program reads (see package adsb).
// Everything else is dropped, including other fields that carry positions.
var keptFields = []string{
	"hex", "flight", "alt_baro", "alt_geom", "gs", "track", "baro_rate", "geom_rate",
	"squawk", "emergency", "category", "lat", "lon", "seen", "seen_pos", "rssi", "messages", "mlat", "tisb",
}

type anonDoc struct {
	Now      float64                      `json:"now"`
	Messages int64                        `json:"messages"`
	Aircraft []map[string]json.RawMessage `json:"aircraft"`
}

func position(a map[string]json.RawMessage) (lat, lon float64, ok bool) {
	rawLat, okLat := a["lat"]
	rawLon, okLon := a["lon"]
	if !okLat || !okLon || json.Unmarshal(rawLat, &lat) != nil || json.Unmarshal(rawLon, &lon) != nil {
		return 0, 0, false
	}
	return lat, lon, true
}

func coordinate(v float64) json.RawMessage {
	return json.RawMessage(strconv.FormatFloat(v, 'f', 6, 64))
}

// distanceKm is an equirectangular approximation, good enough for a coarse filter.
func distanceKm(lat1, lon1, lat2, lon2 float64) float64 {
	const kmPerDegree = 111.195
	x := (lon2 - lon1) * math.Cos((lat1+lat2)/2*math.Pi/180)
	return math.Hypot(x, lat2-lat1) * kmPerDegree
}

// fakeHexBase is the first invented ICAO address. The F0 block is not allocated
// to any state, so invented addresses never look like a real (or military) aircraft.
const fakeHexBase = 0xF00001

// airlineCallsign matches "three letters + flight number", e.g. "DLH4AB".
var airlineCallsign = regexp.MustCompile(`^([A-Z]{3})[0-9][0-9A-Z]*$`)

// identities replaces ICAO addresses and callsigns by invented ones, the same
// replacement for every occurrence, so tracks and flights stay intact.
type identities struct {
	hex      map[string]string
	callsign map[string]string
	prefix   map[string]string
	flights  int
}

func newIdentities() *identities {
	return &identities{hex: map[string]string{}, callsign: map[string]string{}, prefix: map[string]string{}}
}

func (id *identities) fakeHex(h string) string {
	mark := ""
	if strings.HasPrefix(h, "~") { // non-ICAO address (TIS-B), keep the marker
		mark, h = "~", h[1:]
	}
	key := strings.ToLower(h)
	f, ok := id.hex[key]
	if !ok {
		f = fmt.Sprintf("%06x", fakeHexBase+len(id.hex))
		id.hex[key] = f
	}
	return mark + f
}

// fakeCallsign keeps the padding dump1090 writes and the grouping by airline:
// all flights of one airline get the same invented prefix "ZAA", "ZAB", ...
// Other callsigns (registrations) become "ZZ001", "ZZ002", ...
func (id *identities) fakeCallsign(c string) string {
	trimmed := strings.TrimRight(c, " ")
	if trimmed == "" {
		return c
	}
	f, ok := id.callsign[trimmed]
	if !ok {
		id.flights++
		if m := airlineCallsign.FindStringSubmatch(trimmed); m != nil {
			p, ok := id.prefix[m[1]]
			if !ok {
				n := len(id.prefix)
				p = fmt.Sprintf("Z%c%c", 'A'+n/26%26, 'A'+n%26)
				id.prefix[m[1]] = p
			}
			f = fmt.Sprintf("%s%d", p, 100+id.flights)
		} else {
			f = fmt.Sprintf("ZZ%03d", id.flights)
		}
		id.callsign[trimmed] = f
	}
	if pad := len(c) - len(f); pad > 0 {
		f += strings.Repeat(" ", pad)
	}
	return f
}

func (id *identities) replace(a map[string]json.RawMessage) {
	var s string
	if v, ok := a["hex"]; ok && json.Unmarshal(v, &s) == nil {
		a["hex"], _ = json.Marshal(id.fakeHex(s))
	}
	if v, ok := a["flight"]; ok && json.Unmarshal(v, &s) == nil {
		a["flight"], _ = json.Marshal(id.fakeCallsign(s))
	}
}

// Anonymize writes a copy of a recording that no longer shows where and when it
// was made: all positions are shifted by one common offset (their mean moves to
// the new center), times start at AnonymizeStart, the receiver's message counter
// starts at zero, ICAO addresses and callsigns are replaced by invented ones
// and only the fields in keptFields survive.
func Anonymize(es []Entry, w io.Writer, o AnonymizeOptions) (int, error) {
	if len(es) == 0 {
		return 0, errors.New("recording is empty")
	}
	if o.Duration > 0 {
		end := es[0].T + o.Duration.Milliseconds()
		n := 1
		for n < len(es) && es[n].T < end {
			n++
		}
		es = es[:n]
	}
	docs := make([]anonDoc, len(es))
	var sumLat, sumLon float64
	count := 0
	for i, e := range es {
		if err := json.Unmarshal(e.Body, &docs[i]); err != nil {
			return 0, fmt.Errorf("entry %d: %w", i, err)
		}
		for _, a := range docs[i].Aircraft {
			if lat, lon, ok := position(a); ok {
				sumLat += lat
				sumLon += lon
				count++
			}
		}
	}
	if count == 0 {
		return 0, errors.New("recording contains no positions")
	}
	dLat := o.CenterLat - sumLat/float64(count)
	dLon := o.CenterLon - sumLon/float64(count)
	dt := AnonymizeStart.UnixMilli() - es[0].T
	firstMessages := docs[0].Messages
	ids := newIdentities()

	bw := bufio.NewWriter(w)
	for i, d := range docs {
		out := anonDoc{
			// receiver time keeps tenths of a second, as dump1090 writes it
			Now:      math.Round((d.Now+float64(dt)/1000)*10) / 10,
			Messages: d.Messages - firstMessages,
			Aircraft: []map[string]json.RawMessage{},
		}
		for _, a := range d.Aircraft {
			kept := map[string]json.RawMessage{}
			for _, k := range keptFields {
				v, ok := a[k]
				if !ok || ((k == "mlat" || k == "tisb") && string(v) == "[]") {
					continue
				}
				kept[k] = v
			}
			delete(kept, "lat")
			delete(kept, "lon")
			if lat, lon, ok := position(a); ok {
				lat, lon = lat+dLat, lon+dLon
				if o.RadiusKm > 0 && distanceKm(o.CenterLat, o.CenterLon, lat, lon) > o.RadiusKm {
					continue
				}
				kept["lat"], kept["lon"] = coordinate(lat), coordinate(lon)
			}
			ids.replace(kept) // after the radius filter, so the numbers have no gaps
			out.Aircraft = append(out.Aircraft, kept)
		}
		body, err := json.Marshal(out)
		if err != nil {
			return i, err
		}
		line, err := json.Marshal(Entry{T: es[i].T + dt, Body: body})
		if err != nil {
			return i, err
		}
		bw.Write(line)
		bw.WriteByte('\n')
	}
	return len(docs), bw.Flush()
}
