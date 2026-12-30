package adsb

import (
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkValues(t *testing.T, got map[string]*float64, want map[string]float64) {
	t.Helper()
	for name, p := range got {
		w, ok := want[name]
		switch {
		case !ok && p != nil:
			t.Errorf("%s: want none, got %v", name, *p)
		case ok && p == nil:
			t.Errorf("%s: missing, want %v", name, w)
		case ok && math.Abs(*p-w) > 1e-6:
			t.Errorf("%s: got %v, want %v", name, *p, w)
		}
	}
}

func values(s *Stats) map[string]*float64 {
	return map[string]*float64{
		"start": s.Start, "end": s.End, "signal": s.Signal, "peak": s.PeakSignal, "noise": s.Noise,
		"strong": s.StrongSignals, "accepted": s.Accepted, "positions": s.PositionsOK,
		"cpu": s.CPUMillis, "tracks": s.Tracks, "single": s.SingleTracks, "gain": s.GainDB,
	}
}

func TestParseStatsFiles(t *testing.T) {
	for file, want := range map[string]map[string]float64{
		"stats_fa.json": {
			"start": 1700000000, "end": 1700000060, "signal": -12.4, "peak": -1.9, "noise": -31.8,
			"strong": 1350, "accepted": 54000, "positions": 5000, "cpu": 12600,
			"tracks": 42, "single": 11, "gain": 43.9, // adaptive wins over local
		},
		"stats_readsb.json": {
			"start": 1700000000.1, "end": 1700000060.1, "signal": -13.1, "peak": -2.4, "noise": -30.5,
			"strong": 510, "accepted": 51000, "positions": 4600, "cpu": 11020,
			"tracks": 39, "single": 8, "gain": 49.6, // only at the top level
		},
	} {
		t.Run(file, func(t *testing.T) {
			s, err := ParseStats(readTestdata(t, file))
			if err != nil {
				t.Fatal(err)
			}
			checkValues(t, values(s), want)
			if w := s.Window(); math.Abs(w-60) > 1e-6 {
				t.Errorf("window: %v", w)
			}
		})
	}
}

func TestParseStatsGainOrder(t *testing.T) {
	for doc, want := range map[string]float64{
		`{"gain_db":4,"last1min":{"gain_db":3,"local":{"gain_db":2},"adaptive":{"gain_db":1}}}`: 1,
		`{"gain_db":4,"last1min":{"gain_db":3,"local":{"gain_db":2},"adaptive":{}}}`:            2,
		`{"gain_db":4,"last1min":{"gain_db":3}}`:                                                3,
		`{"gain_db":4}`:                                                                         4,
	} {
		s, err := ParseStats([]byte(doc))
		if err != nil || s.GainDB == nil || *s.GainDB != want {
			t.Errorf("%s: err=%v gain=%v, want %v", doc, err, s.GainDB, want)
		}
	}
}

func TestParseStatsMissingAndWrongTypes(t *testing.T) {
	for _, doc := range []string{
		`{}`, `null`, `{"last1min":{}}`, `{"last1min":null}`, `{"last1min":[1]}`,
		`{"last1min":{"start":"a","end":null,"local":5,"cpr":"x","cpu":[1],"tracks":false,"adaptive":7},"gain_db":"max"}`,
		`{"last1min":{"local":{"signal":null,"noise":"-3","accepted":7,"strong_signals":{}},"cpr":{"global_ok":null},"cpu":{"demod":"1"}}}`,
		`{"last1min":{"local":{"accepted":[]}}}`,
		`{"last1min":{"local":{"accepted":[null,"2"]}}}`,
	} {
		s, err := ParseStats([]byte(doc))
		if err != nil {
			t.Errorf("%s: %v", doc, err)
			continue
		}
		checkValues(t, values(s), nil)
		if s.Window() != 0 {
			t.Errorf("%s: window %v", doc, s.Window())
		}
	}
}

func TestParseStatsPartialSums(t *testing.T) {
	s, err := ParseStats([]byte(`{"last1min":{"start":10,"local":{"accepted":[5,"x",2]},
	 "cpr":{"local_ok":9},"cpu":{"demod":0,"reader":"x"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	checkValues(t, values(s), map[string]float64{"start": 10, "accepted": 7, "positions": 9, "cpu": 0})
}

func TestStatsWindowNotPositive(t *testing.T) {
	for _, doc := range []string{
		`{"last1min":{"start":100,"end":100}}`,
		`{"last1min":{"start":100,"end":40}}`,
		`{"last1min":{"end":40}}`,
	} {
		s, err := ParseStats([]byte(doc))
		if err != nil || s.Window() != 0 {
			t.Errorf("%s: err=%v window=%v", doc, err, s.Window())
		}
	}
}

func TestParseStatsDecoderStart(t *testing.T) {
	const last = `"last1min":{"start":100,"end":160}`
	for doc, restarted := range map[string]bool{
		`{` + last + `,"total":{"start":130}}`: true,
		`{` + last + `,"total":{"start":100}}`: true,
		`{` + last + `,"total":{"start":160}}`: true,
		`{` + last + `,"total":{"start":99}}`:  false,
		`{` + last + `,"total":{"start":161}}`: false,
		`{` + last + `,"total":{}}`:            false,
		`{` + last + `,"total":5}`:             false,
		`{` + last + `}`:                       false,
		`{"total":{"start":0}}`:                false,
	} {
		s, err := ParseStats([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Restarted(); got != restarted {
			t.Errorf("%s: restarted %v", doc, got)
		}
	}
}

func TestParseStatsBroken(t *testing.T) {
	for _, doc := range []string{``, `{"last1min":`, `<html>`, `[1,2]`, `"x"`} {
		if _, err := ParseStats([]byte(doc)); err == nil {
			t.Errorf("%q: no error", doc)
		}
		if _, err := ParseReceiver([]byte(doc)); err == nil {
			t.Errorf("receiver %q: no error", doc)
		}
	}
}

func TestParseReceiver(t *testing.T) {
	r, err := ParseReceiver(readTestdata(t, "receiver.json"))
	if err != nil || r.Lat == nil || r.Lon == nil || *r.Lat != 50 || *r.Lon != 8 {
		t.Fatalf("err=%v r=%+v", err, r)
	}
	for _, doc := range []string{
		`{}`, `null`, `{"lat":50}`, `{"lon":8}`, `{"lat":"50","lon":8}`,
		`{"lat":null,"lon":null}`, `{"lat":91,"lon":8}`, `{"lat":50,"lon":-181}`,
	} {
		r, err := ParseReceiver([]byte(doc))
		if err != nil || r.Lat != nil || r.Lon != nil {
			t.Errorf("%s: err=%v r=%+v", doc, err, r)
		}
	}
}

func TestParseHostFile(t *testing.T) {
	h, err := ParseHost(readTestdata(t, "status_piaware.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Service{
		{"piaware", "green", "PiAware 11.1 is running"},
		{"adept", "green", "Connected to FlightAware and logged in"},
		{"mlat", "amber", "Multilateration synchronized with 3 nearby receivers"}, // control character removed
		{"radio", "green", "Received Mode S data recently"},
	}
	if !reflect.DeepEqual(h.Services, want) {
		t.Errorf("services %+v", h.Services)
	}
	if h.PiAwareVersion != "11.1" || h.Dump1090Version != "dump1090-fa 10.2" || h.Uptime == nil || *h.Uptime != 86461 {
		t.Errorf("versions %q %q, uptime %v", h.PiAwareVersion, h.Dump1090Version, h.Uptime)
	}
	if h.Temp == nil || *h.Temp != 52.5 || h.CPU == nil || *h.CPU != 17 {
		t.Errorf("temp %v, cpu %v", h.Temp, h.CPU)
	}
}

func TestParseHostWrongValues(t *testing.T) {
	long := strings.Repeat("ä", 250)
	h, err := ParseHost([]byte(`{
		"piaware": {"status": "blue", "message": "x"},
		"adept": "green",
		"mlat": {"status": "red", "message": "` + long + `"},
		"radio": {"status": "amber", "message": 5},
		"gps": {"status": "green", "message": "not read"},
		"piaware_version": "` + strings.Repeat("9", 50) + `",
		"dump1090_version": 10,
		"system_uptime": -1
	}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Service{{"mlat", "red", strings.Repeat("ä", maxMessage)}, {"radio", "amber", ""}}
	if !reflect.DeepEqual(h.Services, want) {
		t.Errorf("services %+v", h.Services)
	}
	if h.PiAwareVersion != strings.Repeat("9", maxVersion) || h.Dump1090Version != "" || h.Uptime != nil {
		t.Errorf("versions %q %q, uptime %v", h.PiAwareVersion, h.Dump1090Version, h.Uptime)
	}
	h, _ = ParseHost([]byte(`{}`))
	if h.Services != nil || h.PiAwareVersion != "" || h.Uptime != nil {
		t.Errorf("empty document: %+v", h)
	}
}

func TestParseReceiverDecoder(t *testing.T) {
	for doc, want := range map[string]string{
		`{"version":"dump1090-aw 0.9.0","lat":50,"lon":8}`: "dump1090-aw 0.9.0",
		`{"version":"dump1090-aw 0.9.0"}`:                  "dump1090-aw 0.9.0", // no location
		`{"version":" dump1090-aw\u0007 0.9.0 "}`:          "dump1090-aw 0.9.0",
		`{"version":"x 1` + strings.Repeat("0", 60) + `"}`: "x 1" + strings.Repeat("0", maxVersion-3),
		`{"version":"11.1"}`:                               "",
		`{"version":"synthetic"}`:                          "",
		`{"version":"3.14.1 wiedehopf git: abc"}`:          "",
		`{"version":""}`:                                   "",
		`{"version":11}`:                                   "",
		`{}`:                                               "",
	} {
		if r, err := ParseReceiver([]byte(doc)); err != nil || r.Decoder != want {
			t.Errorf("%s: %+v (%v), want %q", doc, r, err, want)
		}
	}
}
