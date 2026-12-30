package store

import (
	"database/sql"
	"fmt"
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

// listPasses reads one page the way the old page-number API did: by walking the keys for the time
// order, by offset otherwise.
func listPasses(d *DB, f PassFilter, sort string, desc bool, page, perPage int) ([]Pass, int, error) {
	pg := PassPaging{Sort: sort, Desc: desc, PerPage: perPage, Page: page}
	for i := 0; ; i++ {
		l, err := d.ListPasses(bg, f, pg)
		if err != nil || !timeSort(sort) || i == page {
			return l.Passes, l.Total, err
		}
		if l.Next == nil {
			return nil, l.Total, nil
		}
		pg.After = l.Next
	}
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
		got, total, err := listPasses(d, c.f, "", true, 0, PerPage)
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
			if q.height >= 0 {
				p.Levels.Add(q.dist, q.height)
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
		got, total, err := listPasses(w.db, f, "", true, 0, PerPage)
		if err != nil || total != len(want) || !eq(ids(got), want) {
			t.Errorf("%s: %v total=%d %v want %v", name, err, total, ids(got), want)
		}
	}
	both := PassFilter{MaxDistM: f64(100), MaxHeightM: f64(1200)}
	// The height counts in the next larger distance step (1 km here): aaaaa3 was at 1000 m height
	// 300 m from the house and is a hit, although not at 100 m.
	check("both", both, "aaaaa4", "aaaaa3", "aaaaa2")
	check("only closer", PassFilter{MaxDistM: f64(100)}, "aaaaa4", "aaaaa3", "aaaaa2", "aaaaa1")
	check("only lower", PassFilter{MaxHeightM: f64(1200)}, "aaaaa4", "aaaaa3", "aaaaa2", "aaaaa1")
	both.Hex = "a2"
	check("both and hex", both, "aaaaa2")
	both.Hex = ""
	// the search reads no tracks
	if _, err := w.db.SQL.Exec(`DELETE FROM tracks`); err != nil {
		t.Fatal(err)
	}
	check("without track", both, "aaaaa4", "aaaaa3", "aaaaa2")
	// without altitude steps (older pass without track): no match
	if _, err := w.db.SQL.Exec(`UPDATE passes SET h1_m = NULL, h2_m = NULL, h5_m = NULL, h10_m = NULL, h20_m = NULL,
		h50_m = NULL, h100_m = NULL, h200_m = NULL`); err != nil {
		t.Fatal(err)
	}
	check("without steps", both)
}

func TestListPassesSortAndPaging(t *testing.T) {
	d := fill(t)
	got, _, _ := listPasses(d, PassFilter{}, "min_dist_m", false, 0, PerPage)
	if !eq(ids(got), []string{"4d21a2", "3c6444", "abc123"}) {
		t.Errorf("sort dist asc: %v", ids(got))
	}
	p1, total, _ := listPasses(d, PassFilter{}, "first_ts", false, 1, 2)
	if total != 3 || !eq(ids(p1), []string{"abc123"}) {
		t.Errorf("page 2: %d %v", total, ids(p1))
	}
	if _, _, err := listPasses(d, PassFilter{}, "id; DROP TABLE passes", false, 0, 10); err == nil {
		t.Error("unknown sort accepted")
	}
}

func TestGetFindTrackAlarms(t *testing.T) {
	d := fill(t)
	got, _, _ := listPasses(d, PassFilter{Hex: "4d21a2"}, "", true, 0, 10)
	p := got[0]
	if !p.Emergency || !p.Alarm || len(p.Squawks) != 2 || p.MinDistM == nil || *p.MinDistM != 500 {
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
	got, _, _ := listPasses(d, PassFilter{}, "min_height_m", false, 0, PerPage)
	if !eq(ids(got), []string{"4d21a2", "3c6444", "abc123"}) {
		t.Errorf("sort: %v", ids(got))
	}
	if _, _, err := listPasses(d, PassFilter{}, "near_height_m", false, 0, PerPage); err == nil {
		t.Error("near_height_m must no longer be a valid sort")
	}
}

func TestPassSourcesStored(t *testing.T) {
	d := fill(t)
	got, _, _ := listPasses(d, PassFilter{}, "sources", false, 0, PerPage)
	if len(got) != 3 || got[0].Sources != "ADS-B, MLAT" {
		t.Errorf("sources: %+v", got)
	}
}

// bulkPasses inserts n passes whose first_ts repeats every three rows.
func bulkPasses(t *testing.T, d *DB, n int) {
	t.Helper()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if _, err := tx.Exec(`INSERT INTO passes(id,hex,first_ts,last_ts,min_dist_m,position_count) VALUES (?,?,?,?,?,1)`,
			i, "aaaaa1", 1_700_000_000_000+int64(i/3)*1000, 0, float64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Walking forward and back by key neither skips nor repeats a row, also among equal first_ts.
func TestListPassesKeyPaging(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	d := w.db
	bulkPasses(t, d, 25)
	for _, desc := range []bool{true, false} {
		var fwd [][]int64
		pg := PassPaging{Desc: desc, PerPage: 10}
		var last PassList
		for {
			l, err := d.ListPasses(bg, PassFilter{}, pg)
			if err != nil || l.Total != 25 || l.More {
				t.Fatalf("desc=%v: %v %d %v", desc, err, l.Total, l.More)
			}
			if pg.After == nil && l.Prev != nil {
				t.Errorf("first page has a previous key")
			}
			var page []int64
			for _, p := range l.Passes {
				page = append(page, p.ID)
			}
			fwd = append(fwd, page)
			last = l
			if l.Next == nil {
				break
			}
			pg.After = l.Next
		}
		if len(fwd) != 3 || len(fwd[0]) != 10 || len(fwd[1]) != 10 || len(fwd[2]) != 5 {
			t.Fatalf("desc=%v pages: %v", desc, fwd)
		}
		seen := map[int64]bool{}
		for _, pgs := range fwd {
			for _, id := range pgs {
				if seen[id] {
					t.Errorf("desc=%v: id %d twice", desc, id)
				}
				seen[id] = true
			}
		}
		if len(seen) != 25 {
			t.Errorf("desc=%v: %d rows", desc, len(seen))
		}
		// and back: the same pages in reverse
		for i := 1; i >= 0; i-- {
			l, err := d.ListPasses(bg, PassFilter{}, PassPaging{Desc: desc, PerPage: 10, Before: last.Prev})
			if err != nil {
				t.Fatal(err)
			}
			var page []int64
			for _, p := range l.Passes {
				page = append(page, p.ID)
			}
			if fmt.Sprint(page) != fmt.Sprint(fwd[i]) {
				t.Errorf("desc=%v back %d: %v want %v", desc, i, page, fwd[i])
			}
			if (i == 0) != (l.Prev == nil) || l.Next == nil {
				t.Errorf("desc=%v back %d: keys %v %v", desc, i, l.Prev, l.Next)
			}
			last = l
		}
	}
}

// Above 10 000 matches the count stops; unindexed sorts are refused, indexed ones and the time order are not.
func TestListPassesManyMatches(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	d := w.db
	bulkPasses(t, d, MaxExactMatches+1)
	l, err := d.ListPasses(bg, PassFilter{}, PassPaging{PerPage: 5})
	if err != nil || !l.More || l.Total != MaxExactMatches || len(l.Passes) != 5 {
		t.Fatalf("time: %v %+v", err, l)
	}
	for _, s := range []string{"last_ts", "type_code", "max_height_m", "position_count", "sources"} {
		if _, err := d.ListPasses(bg, PassFilter{}, PassPaging{Sort: s, PerPage: 5}); err != ErrSortTooMany {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"callsign", "hex", "registration", "min_dist_m", "min_height_m", "einsatz"} {
		if l, err := d.ListPasses(bg, PassFilter{}, PassPaging{Sort: s, PerPage: 5}); err != nil || len(l.Passes) != 5 {
			t.Errorf("%s: %v", s, err)
		}
	}
	// exactly 10 000 matches are still exact and sortable
	if _, err := d.SQL.Exec(`DELETE FROM passes WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	l, err = d.ListPasses(bg, PassFilter{}, PassPaging{Sort: "position_count", PerPage: 5})
	if err != nil || l.More || l.Total != MaxExactMatches {
		t.Errorf("below the limit: %v %+v", err, l)
	}
}

func TestExportPassesBlocks(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	d := w.db
	bulkPasses(t, d, 2500)
	for _, desc := range []bool{true, false} {
		var ids []int64
		blocks := 0
		err := d.ExportPasses(bg, PassFilter{}, desc, func(l []Pass) error {
			blocks++
			if len(l) > ExportBlock {
				t.Errorf("block of %d", len(l))
			}
			for _, p := range l {
				ids = append(ids, p.ID)
			}
			return nil
		})
		if err != nil || len(ids) != 2500 || blocks != 3 {
			t.Fatalf("desc=%v: %v rows=%d blocks=%d", desc, err, len(ids), blocks)
		}
		for i := 1; i < len(ids); i++ {
			if (ids[i-1] < ids[i]) == desc {
				t.Fatalf("desc=%v: order broken at %d: %d, %d", desc, i, ids[i-1], ids[i])
			}
		}
	}
}

// The distance limit picks the altitude step; the step edges belong to the smaller step, and beyond
// 200 km the whole pass counts.
func TestListPassesLevelEdges(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	add := func(key uint64, hex string, minH float64, ps ...[2]float64) { // {dist, height}
		p := pass(key, hex, len(ps))
		minD := 1e9
		for _, q := range ps {
			p.Levels.Add(q[0], q[1])
			if q[0] < minD {
				minD = q[0]
			}
		}
		p.MinDistM, p.MinHeightM, p.FirstTS = minD, &minH, t0.Add(time.Duration(key)*time.Minute)
		w.Add([]zone.Event{{Kind: zone.Closed, Pass: p, Samples: []zone.Sample{sample(0, minD)}}})
	}
	add(1, "bbbbb1", 4000, [2]float64{900, 4000}, [2]float64{1000, 300}) // 300 m at exactly 1 km
	add(2, "bbbbb2", 4000, [2]float64{900, 4000}, [2]float64{1001, 300}) // 300 m just beyond 1 km
	add(3, "bbbbb3", 250, [2]float64{900, 4000}, [2]float64{300000, 250})
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f64 := func(v float64) *float64 { return &v }
	check := func(name string, dist float64, want ...string) {
		t.Helper()
		l, err := w.db.ListPasses(bg, PassFilter{MaxDistM: f64(dist), MaxHeightM: f64(500)}, PassPaging{Desc: true, PerPage: 10})
		if err != nil || !eq(ids(l.Passes), want) {
			t.Errorf("%s: %v %v want %v", name, err, ids(l.Passes), want)
		}
	}
	check("1 km", 1000, "bbbbb1")
	check("1.001 km uses the 2 km step", 1001, "bbbbb2", "bbbbb1")
	check("over 200 km: whole pass", 300000, "bbbbb3")
}

// Hyphens in a registration do not count, whether typed or stored, on both ways of searching.
// A type from an aircraft list can have letters SQLite does not know the case of.
func TestTypeWithAccents(t *testing.T) {
	d := statDB(t)
	exec(t, d, `INSERT INTO passes(hex, type_desc, first_ts) VALUES ('a', 'ÉCUREUIL', 1000), ('b', 'Écureuil', 1000), ('c', 'MÜLLER 50%', 1000), ('d', 'A_1', 1000)`)
	for q, want := range map[string]int{"écureuil": 2, "ÉCU": 2, "cureuil": 2, "müller": 1, "50%": 1, "%": 1, "_": 1, "a_1": 1, "x": 0} {
		l, err := d.ListPasses(bg, PassFilter{Type: q}, PassPaging{PerPage: PerPage})
		if err != nil || l.Total != want {
			t.Errorf("%q: %d, want %d (%v)", q, l.Total, want, err)
		}
	}
}

// With a hyphen a registration has to match as it is, without one hyphens do not count.
func TestRegistrationHyphens(t *testing.T) {
	d := statDB(t)
	for i, reg := range []string{"9H-FIVE", "9HFIVE", "D-ABCD", "9H-FOUR"} {
		if _, err := d.SQL.Exec(`INSERT INTO passes(hex, registration, first_ts, last_ts) VALUES (?, ?, 1000, 2000)`, "abc00"+string(rune('1'+i)), reg); err != nil {
			t.Fatal(err)
		}
	}
	for _, filled := range []bool{false, true} {
		if filled {
			if err := d.fillNames(len(fillSteps)); err != nil {
				t.Fatal(err)
			}
		} else {
			d.names.done.Store(0)
		}
		for q, want := range map[string]int{"9H-FIVE": 1, "9hfive": 2, "hf": 3, "h-f": 2, "DAB": 1, "-": 3, "x": 0} {
			l, err := d.ListPasses(bg, PassFilter{Registration: q}, PassPaging{PerPage: PerPage})
			if err != nil || l.Total != want {
				t.Errorf("filled %v, %q: %d, want %d (%v)", filled, q, l.Total, want, err)
			}
		}
	}
}

// Every alert shows, whether its mail went out or not.
func TestAlarmOfPass(t *testing.T) {
	d := statDB(t)
	exec(t, d, `INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (1, 'a', 1000, 2000), (2, 'b', 1000, 2000)`)
	exec(t, d, `INSERT INTO alarms(pass_id, rule_name, ts, status) VALUES (1, 'r', 1500, 'mail_off')`)
	l, err := d.ListPasses(bg, PassFilter{}, PassPaging{PerPage: PerPage})
	if err != nil || len(l.Passes) != 2 {
		t.Fatal(l, err)
	}
	for _, p := range l.Passes {
		if p.Alarm != (p.ID == 1) {
			t.Errorf("overflight %d: alert %v", p.ID, p.Alarm)
		}
	}
}
