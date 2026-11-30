package store

import (
	"database/sql"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func fill(t *testing.T) *DB {
	w, _ := newW(t)
	w.Flush(t0)
	mk := func(key uint64, hex, cs string, startSec int, dist, minH float64, em bool) zone.Event {
		p := pass(key, hex, 5)
		p.Callsign, p.MinDistM, p.MinHeightM, p.Emergency = cs, dist, &minH, em
		p.Sources = "ADS-B, MLAT"
		p.FirstTS = t0.Add(time.Duration(startSec) * time.Second)
		p.LastTS = p.FirstTS.Add(5 * time.Second)
		if !em {
			p.Squawks = []string{"1000"}
		}
		s := sample(startSec, dist)
		s.TS = p.FirstTS
		return zone.Event{Kind: zone.Closed, Pass: p, Samples: []zone.Sample{s}}
	}
	w.Add([]zone.Event{
		mk(1, "3c6444", "DLH100", 0, 900, 700, false),
		mk(2, "4d21a2", "RYR9_X", 3600, 500, 300, true),
		mk(3, "abc123", "dlh200", 7200, 2000, 1200, false),
	})
	w.AddAlarm(AlarmRec{Rule: "R", Hex: "4d21a2", TS: t0.Add(3601 * time.Second), Trigger: t0.Add(3601 * time.Second), Status: "gesendet", Attempt: 1})
	if err := w.Flush(t0.Add(10000 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return w.db
}

func ids(ps []Pass) []string {
	var o []string
	for _, p := range ps {
		o = append(o, p.Hex)
	}
	return o
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestListPassesFilters(t *testing.T) {
	d := fill(t)
	f64 := func(v float64) *float64 { return &v }
	cases := []struct {
		name string
		f    PassFilter
		want []string // newest first
	}{
		{"all", PassFilter{}, []string{"abc123", "4d21a2", "3c6444"}},
		{"callsign case-insens", PassFilter{Callsign: "DLH"}, []string{"abc123", "3c6444"}},
		{"underscore is literal", PassFilter{Callsign: "_"}, []string{"4d21a2"}},
		{"percent is literal", PassFilter{Callsign: "%"}, nil},
		{"hex", PassFilter{Hex: "C64"}, []string{"3c6444"}},
		{"closer", PassFilter{MaxDistM: f64(1000)}, []string{"4d21a2", "3c6444"}},
		// lowest flight altitude (min_height_m): 3c6444 700 m, 4d21a2 300 m, abc123 1200 m
		{"lower", PassFilter{MaxHeightM: f64(600)}, []string{"4d21a2"}},
		{"lower, all", PassFilter{MaxHeightM: f64(5000)}, []string{"abc123", "4d21a2", "3c6444"}},
		{"alarm", PassFilter{OnlyAlarm: true}, []string{"4d21a2"}},
		{"emergency", PassFilter{OnlyEmergency: true}, []string{"4d21a2"}},
		{"time", PassFilter{From: t0.Add(time.Hour), To: t0.Add(2 * time.Hour)}, []string{"4d21a2"}},
		{"combined", PassFilter{Callsign: "dlh", MaxDistM: f64(1000)}, []string{"3c6444"}},
	}
	for _, c := range cases {
		got, total, err := d.ListPasses(c.f, "", true, 0, PerPage)
		if err != nil || total != len(c.want) || !eq(ids(got), c.want) {
			t.Errorf("%s: %v total=%d %v want %v", c.name, err, total, ids(got), c.want)
		}
	}
}

// "Closer than" and "lower than" together must hold at the same recorded position.
func TestListPassesCloseAndLow(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	type pos struct{ dist, height float64 } // height < 0: unknown
	add := func(key uint64, hex string, ps ...pos) {
		minD, minH := 1e9, 1e9
		p := pass(key, hex, len(ps))
		var ss []zone.Sample
		for i, q := range ps {
			s := sample(i, q.dist)
			s.TS = t0.Add(time.Duration(i) * time.Second)
			s.HeightM = nil
			if q.height >= 0 {
				h := q.height
				s.HeightM = &h
				if h < minH {
					minH = h
				}
			}
			if q.dist < minD {
				minD = q.dist
			}
			ss = append(ss, s)
		}
		p.MinDistM, p.MinHeightM, p.FirstTS = minD, &minH, t0.Add(time.Duration(key)*time.Minute)
		w.Add([]zone.Event{{Kind: zone.Closed, Pass: p, Samples: ss}})
	}
	add(1, "aaaaa1", pos{8000, 0}, pos{100, 2000})                  // low elsewhere, high at the house
	add(2, "aaaaa2", pos{8000, 3000}, pos{100, 1200})               // low at the house, exactly on both limits
	add(3, "aaaaa3", pos{8000, 500}, pos{50, -1}, pos{300, 1000})   // close only without altitude
	add(4, "aaaaa4", pos{8000, 500}, pos{80, 900}, pos{6000, 4000}) // low at the house
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f64 := func(v float64) *float64 { return &v }
	check := func(name string, f PassFilter, want ...string) {
		t.Helper()
		got, total, err := w.db.ListPasses(f, "", true, 0, PerPage)
		if err != nil || total != len(want) || !eq(ids(got), want) {
			t.Errorf("%s: %v total=%d %v want %v", name, err, total, ids(got), want)
		}
	}
	both := PassFilter{MaxDistM: f64(100), MaxHeightM: f64(1200)}
	check("both", both, "aaaaa4", "aaaaa2")
	check("only closer", PassFilter{MaxDistM: f64(100)}, "aaaaa4", "aaaaa3", "aaaaa2", "aaaaa1")
	check("only lower", PassFilter{MaxHeightM: f64(1200)}, "aaaaa4", "aaaaa3", "aaaaa2", "aaaaa1")
	both.Hex = "a2"
	check("both and hex", both, "aaaaa2")
	// track deleted by the retention: cannot be checked, no match
	if _, err := w.db.SQL.Exec(`DELETE FROM positions`); err != nil {
		t.Fatal(err)
	}
	both.Hex = ""
	check("without track", both)
}

func TestListPassesSortAndPaging(t *testing.T) {
	d := fill(t)
	got, _, _ := d.ListPasses(PassFilter{}, "min_dist_m", false, 0, PerPage)
	if !eq(ids(got), []string{"4d21a2", "3c6444", "abc123"}) {
		t.Errorf("sort dist asc: %v", ids(got))
	}
	p1, total, _ := d.ListPasses(PassFilter{}, "first_ts", false, 1, 2)
	if total != 3 || !eq(ids(p1), []string{"abc123"}) {
		t.Errorf("page 2: %d %v", total, ids(p1))
	}
	if _, _, err := d.ListPasses(PassFilter{}, "id; DROP TABLE passes", false, 0, 10); err == nil {
		t.Error("unknown sort accepted")
	}
	all, _, _ := d.ListPasses(PassFilter{}, "", true, 0, 0)
	if len(all) != 3 {
		t.Errorf("perPage 0 = all: %d", len(all))
	}
}

func TestGetFindTrackAlarms(t *testing.T) {
	d := fill(t)
	got, _, _ := d.ListPasses(PassFilter{Hex: "4d21a2"}, "", true, 0, 10)
	p := got[0]
	if !p.Emergency || !p.AlarmSent || len(p.Squawks) != 2 || p.MinDistM == nil || *p.MinDistM != 500 {
		t.Errorf("row: %+v", p)
	}
	g, err := d.GetPass(p.ID)
	if err != nil || g.Hex != "4d21a2" {
		t.Errorf("get: %v %+v", err, g)
	}
	if _, err := d.GetPass(9999); err != sql.ErrNoRows {
		t.Errorf("missing: %v", err)
	}
	f, err := d.FindPass("4D21A2", t0.Add(3601*time.Second))
	if err != nil || f.ID != p.ID {
		t.Errorf("find: %v %+v", err, f)
	}
	if _, err := d.FindPass("4d21a2", t0.Add(20*time.Hour)); err != sql.ErrNoRows {
		t.Errorf("find late: %v", err)
	}
	tr, err := d.PassTrack(p.ID)
	if err != nil || len(tr) != 1 || tr[0].AltGeomFt == nil || tr[0].HeightM == nil || tr[0].AltBaroFt != nil {
		t.Errorf("track: %v %+v", err, tr)
	}
	al, err := d.PassAlarms(p.ID)
	if err != nil || len(al) != 1 || al[0].Rule != "R" {
		t.Errorf("alarms: %v %+v", err, al)
	}
}

func TestSortByAltitude(t *testing.T) {
	d := fill(t)
	got, _, _ := d.ListPasses(PassFilter{}, "min_height_m", false, 0, PerPage)
	if !eq(ids(got), []string{"4d21a2", "3c6444", "abc123"}) {
		t.Errorf("sort: %v", ids(got))
	}
	if _, _, err := d.ListPasses(PassFilter{}, "near_height_m", false, 0, PerPage); err == nil {
		t.Error("near_height_m must no longer be a valid sort")
	}
}

func TestPassSourcesStored(t *testing.T) {
	d := fill(t)
	got, _, _ := d.ListPasses(PassFilter{}, "sources", false, 0, PerPage)
	if len(got) != 3 || got[0].Sources != "ADS-B, MLAT" {
		t.Errorf("sources: %+v", got)
	}
}
