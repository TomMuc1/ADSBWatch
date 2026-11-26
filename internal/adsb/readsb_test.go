package adsb_test

import (
	"testing"

	"adsbwatch/internal/adsb"
)

func TestReadsbSampleMatchesDump1090(t *testing.T) {
	fa := readEntries(t, samplePath)
	rs := readEntries(t, readsbSamplePath)
	if len(fa) != len(rs) {
		t.Fatalf("entries: %d != %d", len(fa), len(rs))
	}
	same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	moved, withReg := 0, 0
	flags := map[int]bool{}
	for i := range fa {
		x, err := adsb.Parse(fa[i].Body)
		if err != nil {
			t.Fatal(err)
		}
		y, err := adsb.Parse(rs[i].Body)
		if err != nil {
			t.Fatal(err)
		}
		if x.Source != adsb.SourceDump1090 || y.Source != adsb.SourceReadsb {
			t.Fatalf("entry %d: source %q / %q", i, x.Source, y.Source)
		}
		if len(x.Aircraft) != len(y.Aircraft) {
			t.Fatalf("entry %d: %d != %d aircraft", i, len(x.Aircraft), len(y.Aircraft))
		}
		for j, a := range x.Aircraft {
			b := y.Aircraft[j]
			if a.Hex != b.Hex || !same(a.AltBaro, b.AltBaro) || !same(a.AltGeom, b.AltGeom) || a.Ground != b.Ground {
				t.Fatalf("entry %d: %+v != %+v", i, a, b)
			}
			if a.HasPos() && a.SeenPos != nil && *a.SeenPos > staleAfter_s {
				moved++
				if b.HasPos() {
					t.Fatalf("entry %d %s: outdated position taken over", i, b.Hex)
				}
			} else if !same(a.Lat, b.Lat) || !same(a.Lon, b.Lon) {
				t.Fatalf("entry %d %s: position differs", i, b.Hex)
			}
			if b.Registration != "" {
				withReg++
			}
			if b.DBFlags != nil {
				flags[*b.DBFlags] = true
			}
		}
	}
	if moved == 0 || withReg == 0 || !flags[1] || !flags[2] {
		t.Errorf("sample lacks cases: moved=%d withReg=%d flags=%v", moved, withReg, flags)
	}
}

func TestParseReadsbFields(t *testing.T) {
	s, err := adsb.Parse([]byte(`{"aircraft":[
	 {"hex":"f00001","r":"ZZ-ABC ","t":"A320","desc":"AIRBUS A-320","ownOp":"Example Air","dbFlags":3},
	 {"hex":"f00002","rr_lat":50.1,"rr_lon":8.1},
	 {"hex":"f00003","lastPosition":{"lat":50.2,"lon":8.2,"seen_pos":90}}]}`))
	if err != nil || len(s.Aircraft) != 3 || s.Source != adsb.SourceReadsb {
		t.Fatalf("err=%v s=%+v", err, s)
	}
	a := s.Aircraft[0]
	if a.Registration != "ZZ-ABC" || a.TypeCode != "A320" || a.TypeDesc != "AIRBUS A-320" ||
		a.Operator != "Example Air" || a.DBFlags == nil || *a.DBFlags != 3 {
		t.Errorf("database fields: %+v", a)
	}
	for _, b := range s.Aircraft[1:] {
		if b.HasPos() || b.DBFlags != nil {
			t.Errorf("%s: %+v", b.Hex, b)
		}
	}
	// a single readsb-only key is enough
	s, _ = adsb.Parse([]byte(`{"aircraft":[{"hex":"f00004","rr_lat":50.1,"rr_lon":8.1}]}`))
	if s.Source != adsb.SourceReadsb {
		t.Errorf("source: %q", s.Source)
	}
}
