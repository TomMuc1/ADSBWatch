package adsb

import (
	"encoding/json"
	"errors"
)

// Stats holds the values ADSBWatch uses from stats.json (dump1090-fa and
// readsb), taken from the "last1min" section except DecoderStart. Every field is
// optional.
type Stats struct {
	Start, End *float64 // bounds of the window, unix seconds
	// DecoderStart is "total.start": when the decoder began counting, unix seconds.
	DecoderStart *float64

	Signal, PeakSignal, Noise *float64 // dBFS
	StrongSignals             *float64 // count
	Accepted                  *float64 // count, sum over all correction levels
	PositionsOK               *float64 // count, cpr global_ok + local_ok
	CPUMillis                 *float64 // decoder CPU time, sum of all "cpu" entries
	Tracks, SingleTracks      *float64 // count, tracks all / single_message
	GainDB                    *float64
}

// Window is the length of the window in seconds, 0 if unknown or not positive.
func (s *Stats) Window() float64 {
	if s.Start == nil || s.End == nil || *s.End <= *s.Start {
		return 0
	}
	return *s.End - *s.Start
}

// Restarted tells whether the decoder started within the window. Such a window
// can hold values far too high.
func (s *Stats) Restarted() bool {
	return s.Window() > 0 && s.DecoderStart != nil && *s.DecoderStart >= *s.Start && *s.DecoderStart <= *s.End
}

// obj returns the object stored under k, nil if missing or not an object.
func obj(m map[string]json.RawMessage, k string) map[string]json.RawMessage {
	var o map[string]json.RawMessage
	if raw, ok := m[k]; !ok || json.Unmarshal(raw, &o) != nil {
		return nil
	}
	return o
}

// add adds the non-nil values to sum, which stays nil as long as there is none.
func add(sum *float64, values ...*float64) *float64 {
	for _, v := range values {
		if v == nil {
			continue
		}
		if sum == nil {
			sum = new(float64)
		}
		*sum += *v
	}
	return sum
}

// numList returns the sum of a list of numbers, nil if it is none.
func numList(m map[string]json.RawMessage, k string) *float64 {
	var l []json.RawMessage
	if raw, ok := m[k]; !ok || json.Unmarshal(raw, &l) != nil {
		return nil
	}
	var sum *float64
	for _, raw := range l {
		var f *float64
		if json.Unmarshal(raw, &f) == nil {
			sum = add(sum, f)
		}
	}
	return sum
}

// ParseStats decodes a stats.json document. Only a document that is not a
// JSON object is an error; missing or unexpected fields are left nil.
func ParseStats(data []byte) (*Stats, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	last := obj(doc, "last1min")
	local, cpr, tracks := obj(last, "local"), obj(last, "cpr"), obj(last, "tracks")
	s := &Stats{
		Start:         num(last, "start"),
		End:           num(last, "end"),
		DecoderStart:  num(obj(doc, "total"), "start"),
		Signal:        num(local, "signal"),
		PeakSignal:    num(local, "peak_signal"),
		Noise:         num(local, "noise"),
		StrongSignals: num(local, "strong_signals"),
		Accepted:      numList(local, "accepted"),
		PositionsOK:   add(nil, num(cpr, "global_ok"), num(cpr, "local_ok")),
		Tracks:        num(tracks, "all"),
		SingleTracks:  num(tracks, "single_message"),
	}
	cpu := obj(last, "cpu")
	for k := range cpu {
		s.CPUMillis = add(s.CPUMillis, num(cpu, k))
	}
	// The place of the gain differs between decoders and versions.
	for _, g := range []*float64{
		num(obj(last, "adaptive"), "gain_db"), num(local, "gain_db"),
		num(last, "gain_db"), num(doc, "gain_db"),
	} {
		if g != nil {
			s.GainDB = g
			break
		}
	}
	return s, nil
}

// Host holds the values ADSBWatch uses from the status.json of PiAware. They
// describe the whole device of the receiver. Nothing else is read from the file.
type Host struct {
	Temp *float64 // CPU temperature, °C
	CPU  *float64 // CPU load, percent
	Time *float64 // when the file was written, by the receiver's clock
}

// ParseHost decodes a status.json document. Only a document that is not a
// JSON object is an error; missing, unexpected or implausible values are nil.
func ParseHost(data []byte) (*Host, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil { // null
		return nil, errors.New("not a JSON object")
	}
	within := func(k string, min, max float64) *float64 {
		if v := num(doc, k); v != nil && *v >= min && *v <= max {
			return v
		}
		return nil
	}
	return &Host{
		Temp: within("cpu_temp_celcius", -40, 150), // spelled like this by PiAware
		CPU:  within("cpu_load_percent", 0, 100),
		Time: num(doc, "time"),
	}, nil
}

// Receiver holds the values ADSBWatch uses from receiver.json.
type Receiver struct {
	Lat, Lon *float64 // antenna location; both set or both nil
}

// ParseReceiver decodes a receiver.json document.
func ParseReceiver(data []byte) (*Receiver, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	lat, lon := num(doc, "lat"), num(doc, "lon")
	if lat == nil || lon == nil || *lat < -90 || *lat > 90 || *lon < -180 || *lon > 180 {
		return &Receiver{}, nil
	}
	return &Receiver{Lat: lat, Lon: lon}, nil
}
