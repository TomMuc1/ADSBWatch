package adsb

import "testing"

func TestParseFull(t *testing.T) {
	s, err := Parse([]byte(`{"now":1700000000.5,"messages":123,"aircraft":[
	 {"hex":"3C6444","flight":"DLH123  ","alt_baro":35000,"alt_geom":35300,"gs":450.2,"track":91.5,
	  "baro_rate":-64,"squawk":"1000","emergency":"none","category":"A3","lat":50.1,"lon":8.6,
	  "seen":0.4,"seen_pos":1.2,"rssi":-12.5,"mlat":[],"tisb":[]}]}`))
	if err != nil || len(s.Aircraft) != 1 {
		t.Fatalf("err=%v s=%+v", err, s)
	}
	a := s.Aircraft[0]
	if a.Hex != "3c6444" || a.Flight != "DLH123" || *a.AltBaro != 35000 || *a.AltGeom != 35300 ||
		a.Ground || !a.HasPos() || *a.BaroRate != -64 || a.MLAT || a.TISB || a.Squawk != "1000" {
		t.Errorf("unexpected: %+v", a)
	}
	if s.Now != 1700000000.5 || s.Messages != 123 {
		t.Errorf("header: %+v", s)
	}
}

func TestParseGroundAndMissing(t *testing.T) {
	s, err := Parse([]byte(`{"aircraft":[{"hex":"aaaaaa","alt_baro":"ground"},{"hex":"bbbbbb"},{"flight":"NOHEX"}]}`))
	if err != nil || len(s.Aircraft) != 2 {
		t.Fatalf("err=%v n=%d", err, len(s.Aircraft))
	}
	g := s.Aircraft[0]
	if !g.Ground || g.AltBaro != nil || g.HasPos() {
		t.Errorf("ground: %+v", g)
	}
}

func TestParseRobustTypes(t *testing.T) {
	// wrong types must not fail the document or other fields
	s, err := Parse([]byte(`{"aircraft":[{"hex":"cccccc","gs":"fast","lat":50,"lon":"x","flight":5,"mlat":["lat","lon"],"tisb":["gs"]},"junk",42]}`))
	if err != nil || len(s.Aircraft) != 1 {
		t.Fatalf("err=%v n=%d", err, len(s.Aircraft))
	}
	a := s.Aircraft[0]
	if a.GS != nil || a.HasPos() || a.Flight != "" || !a.MLAT || !a.TISB {
		t.Errorf("unexpected: %+v", a)
	}
}

func TestParsePositionSource(t *testing.T) {
	s, err := Parse([]byte(`{"aircraft":[
	  {"hex":"aaaaa1","lat":50,"lon":8,"mlat":["lat","lon"],"tisb":[]},
	  {"hex":"aaaaa2","lat":50,"lon":8,"mlat":["altitude"],"tisb":["lat","lon"]},
	  {"hex":"aaaaa3","lat":50,"lon":8,"mlat":"lat"}]}`))
	if err != nil || len(s.Aircraft) != 3 {
		t.Fatalf("err=%v n=%d", err, len(s.Aircraft))
	}
	for i, want := range [][4]bool{{true, true, false, false}, {true, false, true, true}, {false, false, false, false}} {
		a := s.Aircraft[i]
		if got := [4]bool{a.MLAT, a.MLATPos, a.TISB, a.TISBPos}; got != want {
			t.Errorf("%s: mlat, mlat pos, tisb, tisb pos = %v, want %v", a.Hex, got, want)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	if _, err := Parse([]byte(`nope`)); err == nil {
		t.Error("expected error")
	}
	if s, err := Parse([]byte(`{}`)); err != nil || len(s.Aircraft) != 0 {
		t.Error("empty doc should parse")
	}
}
