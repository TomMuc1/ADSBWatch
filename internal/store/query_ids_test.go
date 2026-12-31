package store

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

// listPassesTwice is the search as it was before the page came from the counted ids: it counts the
// matches, then searches again for the page.
func listPassesTwice(d *DB, f PassFilter, pg PassPaging) (PassList, error) {
	var out PassList
	where, args := f.where(nil)
	if err := d.SQL.QueryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM passes`+where+` LIMIT ?)`,
		append(args[:len(args):len(args)], MaxExactMatches+1)...).Scan(&out.Total); err != nil {
		return out, err
	}
	var err error
	if timeSort(pg.Sort) {
		out.Passes, out.Prev, out.Next, err = onDB(d).keyPage(where, args, "first_ts", false, pg)
		return out, err
	}
	dir := dirSQL(pg.Desc)
	rows, err := d.SQL.Query(`SELECT `+passCols+` FROM passes`+where+` ORDER BY `+passSorts[pg.Sort]+` `+dir+` NULLS LAST, id `+dir+` LIMIT ? OFFSET ?`,
		append(args[:len(args):len(args)], pg.PerPage, pg.Page*pg.PerPage)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Passes, err = scanPasses(rows)
	return out, err
}

// matchingPasses fills d with n passes that match every filter of idFilters and some that match none.
func matchingPasses(t *testing.T, d *DB, n int) {
	t.Helper()
	rnd := rand.New(rand.NewSource(int64(n)))
	or := func(v any) any { // now and then a missing value
		if rnd.Intn(6) == 0 {
			return nil
		}
		return v
	}
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const other = 300
	for i, k := range rnd.Perm(n + other) {
		id, ts := i+1, t0.UnixMilli()+int64(rnd.Intn((n+other)/3+1))*1000
		cs, hex, reg, typ, ein, em, dist, height := "EXA", "abc", "D-EX", "A320", []string{"mil", "mil?"}[rnd.Intn(2)], 1, 1000.0, 300.0
		if k >= n {
			cs, hex, reg, typ, ein, em, dist, height = "ZZZ", "fff", "N-ZZ", "B738", "gov", 0, 9000, 5000
			ts += 100 * 86400_000
		}
		height += float64(rnd.Intn(50))
		if _, err := tx.Exec(`INSERT INTO passes(id,hex,callsign,registration,type_code,first_ts,last_ts,min_dist_m,min_height_m,max_height_m,
			`+levelCols[0]+`,emergency,position_count,sources,einsatz) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, fmt.Sprintf("%s%03x", hex, rnd.Intn(500)), fmt.Sprint(cs, rnd.Intn(40)), fmt.Sprint(reg, rnd.Intn(40)), typ, ts, or(ts+5000),
			dist-float64(rnd.Intn(50)), height, or(height+float64(rnd.Intn(900))), height, em, rnd.Intn(20), or("ADS-B"), ein); err != nil {
			t.Fatal(err)
		}
		if k < n {
			if _, err := tx.Exec(`INSERT INTO alarms(pass_id,ts) VALUES (?,?)`, id, ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func idFilters() map[string]PassFilter {
	dist, height := 1000.0, 400.0
	return map[string]PassFilter{
		"to": {To: t0.Add(50 * 24 * time.Hour)}, "from and to": {From: t0, To: t0.Add(50 * 24 * time.Hour)},
		"callsign": {Callsign: "exa"}, "hex": {Hex: "ABC"}, "registration": {Registration: "d-ex"}, "type": {Type: "a32"},
		"close": {MaxDistM: &dist}, "low": {MaxHeightM: &height}, "close and low": {MaxDistM: &dist, MaxHeightM: &height},
		"alarm": {OnlyAlarm: true}, "emergency": {OnlyEmergency: true}, "mil": {Einsatz: "mil"},
		"several": {Callsign: "exa", OnlyAlarm: true, OnlyEmergency: true, From: t0},
	}
}

// The page read by the counted ids is the one a second search finds: every filter, sort, direction
// and page, forward and back, below and above the limit.
func TestListPassesByIDs(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 100, 101, maxIDPage, maxIDPage + 1} {
		w, _ := newW(t)
		w.Flush(t0)
		w.recalcWG.Wait() // the missions are re-evaluated after opening: not those of the test
		d := w.db
		matchingPasses(t, d, n)
		per := PerPage
		if n > 500 {
			per = 900 // few pages keep the test short
		}
		for name, f := range idFilters() {
			same := func(pg PassPaging) PassList {
				t.Helper()
				got, err := d.ListPasses(bg, f, pg)
				want, err2 := listPassesTwice(d, f, pg)
				if err != nil || err2 != nil {
					t.Fatalf("%d %s %+v: %v %v", n, name, pg, err, err2)
				}
				if got.Total != n {
					t.Fatalf("%d %s: total %d", n, name, got.Total)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%d %s %+v: differs", n, name, pg)
				}
				return got
			}
			for _, desc := range []bool{true, false} {
				pg := PassPaging{Desc: desc, PerPage: per}
				l, seen := same(pg), 0
				for seen = len(l.Passes); l.Next != nil; seen += len(l.Passes) {
					pg.After = l.Next
					l = same(pg)
				}
				if seen != n {
					t.Fatalf("%d %s: %d rows on all pages", n, name, seen)
				}
				for pg.After = nil; l.Prev != nil; {
					pg.Before = l.Prev
					l = same(pg)
				}
				for sort := range passSorts {
					if timeSort(sort) {
						continue
					}
					if n > 500 && name != "callsign" && name != "close and low" {
						continue // the sorts of the large sets do not depend on the filter, two are enough
					}
					for page := 0; page <= n/per+1; page++ {
						same(PassPaging{Sort: sort, Desc: desc, PerPage: per, Page: page})
					}
				}
			}
		}
	}
}

// The page is looked up by id, not by walking the index of the sort column.
func TestListPassesByIDsPlan(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	d := w.db
	matchingPasses(t, d, 50)
	const where = " WHERE id IN (3,5,8)"
	for _, q := range []string{
		where + ` ORDER BY +first_ts DESC, id DESC LIMIT 101`,
		where + ` AND +first_ts <= 5 AND (+first_ts < 5 OR id < 3) ORDER BY +first_ts DESC, id DESC LIMIT 101`,
		where + ` ORDER BY +min_dist_m ASC NULLS LAST, id ASC LIMIT 100 OFFSET 0`,
	} {
		rows, err := d.SQL.Query(`EXPLAIN QUERY PLAN SELECT ` + passCols + ` FROM passes` + q)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var a, b, c int
			var s string
			if err := rows.Scan(&a, &b, &c, &s); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, s)
		}
		rows.Close()
		if p := strings.Join(plan, "; "); !strings.Contains(p, "USING INTEGER PRIMARY KEY (rowid=?)") || strings.Contains(p, "USING INDEX") {
			t.Errorf("%s: %s", q, p)
		}
	}
}

// The page of a large set is found in the index of the sort column alone; only its overflights are read.
func TestListPassesWalkPlan(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	matchingPasses(t, w.db, 50)
	for col := range sortIndexed {
		for _, dir := range []string{"ASC", "DESC"} {
			rows, err := w.db.SQL.Query(`EXPLAIN QUERY PLAN SELECT id FROM passes WHERE +id IN (3,5,8)
				ORDER BY ` + col + ` ` + dir + ` NULLS LAST, id ` + dir + ` LIMIT 100 OFFSET 100`)
			if err != nil {
				t.Fatal(err)
			}
			p := ""
			for rows.Next() {
				var a, b, c int
				var s string
				if err := rows.Scan(&a, &b, &c, &s); err != nil {
					t.Fatal(err)
				}
				p += s + "; "
			}
			rows.Close()
			if !strings.Contains(p, "USING COVERING INDEX passes_"+col) && !(col == "hex" && strings.Contains(p, "USING COVERING INDEX passes_hex_ts")) {
				t.Errorf("%s %s: %s", col, dir, p)
			}
		}
	}
}

// Emergencies are found through their own index, alone and together with other filters.
func TestEmergencyPlan(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	d := w.db
	matchingPasses(t, d, 50)
	dist := 1000.0
	for name, f := range map[string]PassFilter{
		"alone": {OnlyEmergency: true}, "alarm": {OnlyEmergency: true, OnlyAlarm: true}, "callsign": {OnlyEmergency: true, Callsign: "exa"},
		"from": {OnlyEmergency: true, From: t0}, "from and to": {OnlyEmergency: true, From: t0, To: t0.Add(24 * time.Hour)},
		"close": {OnlyEmergency: true, MaxDistM: &dist}, "low": {OnlyEmergency: true, MaxHeightM: &dist}, "mil": {OnlyEmergency: true, Einsatz: "any"},
	} {
		where, args := f.where(nil)
		rows, err := d.SQL.Query(`EXPLAIN QUERY PLAN SELECT id FROM passes`+where+` LIMIT 10001`, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var a, b, c int
			var s string
			if err := rows.Scan(&a, &b, &c, &s); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, s)
		}
		rows.Close()
		if p := strings.Join(plan, "; "); !strings.Contains(p, "passes_emergency") {
			t.Errorf("%s: %s", name, p)
		}
	}
}

// The export gives every match once, in the order of time, however it finds them.
func TestExportSameAsList(t *testing.T) {
	t.Parallel()
	for _, n := range []int{2300, MaxExactMatches + 50} {
		exportSameAsList(t, n)
	}
}

func exportSameAsList(t *testing.T, n int) {
	t.Helper()
	d := statDB(t)
	matchingPasses(t, d, n)
	filters := idFilters()
	filters["none"] = PassFilter{}
	for name, f := range filters {
		for _, desc := range []bool{true, false} {
			want, err := listPassesTwice(d, f, PassPaging{Desc: desc, PerPage: 1 << 30})
			if err != nil {
				t.Fatal(err)
			}
			var got []Pass
			if err := d.ExportPasses(bg, f, desc, func(l []Pass) error { got = append(got, l...); return nil }); err != nil {
				t.Fatal(name, err)
			}
			if len(got) < n || !reflect.DeepEqual(got, want.Passes) {
				t.Errorf("%s desc=%v: %d overflights, want %d, or another order", name, desc, len(got), len(want.Passes))
			}
		}
	}
}

// A type many overflights have next to a time with more than fewInTime of them gives what a plain
// search does.
func TestTypeInTime(t *testing.T) {
	d := statDB(t) // without a writer: it would assess the missions anew between two searches
	matchingPasses(t, d, 26000)
	// Half the matches get another type, so that the type decides something within the time.
	if _, err := d.SQL.Exec(`UPDATE passes SET type_code = 'B77W' WHERE type_code = 'A320' AND id % 2 = 0`); err != nil {
		t.Fatal(err)
	}
	mid := t0.Add(6000 * time.Second) // about 18 000 of the 26 000
	for name, f := range map[string]PassFilter{
		"few": {Type: "a32", To: mid}, "many": {Type: "a32", From: t0}, "callsign too": {Type: "a32", Callsign: "exa1", To: mid},
	} {
		var inTime int
		where, args := PassFilter{From: f.From, To: f.To}.where(nil)
		if err := d.SQL.QueryRow(`SELECT COUNT(*) FROM passes`+where, args...).Scan(&inTime); err != nil || inTime <= fewInTime || inTime > typeInTime {
			t.Fatalf("%s: %d overflights in the time, %v", name, inTime, err)
		}
		for _, desc := range []bool{true, false} {
			pg := PassPaging{Sort: "first_ts", Desc: desc, PerPage: 50}
			got, err := d.ListPasses(bg, f, pg)
			if err != nil {
				t.Fatal(err)
			}
			want, err := listPassesTwice(d, f, pg)
			if err != nil {
				t.Fatal(err)
			}
			if want.Total > MaxExactMatches {
				want.Total, want.More = MaxExactMatches, true
			}
			if want.Total == 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("%s desc=%v: got %d (more %v), want %d (more %v), or other rows", name, desc, got.Total, got.More, want.Total, want.More)
			}
		}
	}
}

// "With alarm" next to every other part of a filter gives what a plain search does: few and many
// alarms, several per overflight, and alarms without an overflight.
func TestOnlyAlarm(t *testing.T) {
	t.Parallel()
	for _, n := range []int{400, MaxExactMatches + 2000} {
		d := statDB(t)
		matchingPasses(t, d, n)
		for _, q := range []string{
			`INSERT INTO alarms(pass_id, ts) SELECT pass_id, ts + 1 FROM alarms WHERE pass_id % 3 = 0`,
			`INSERT INTO alarms(pass_id, ts) SELECT NULL, ts FROM alarms WHERE pass_id % 5 = 0`,
			// Some that match the other parts, too, but have no alarm.
			`DELETE FROM alarms WHERE pass_id % 20 = 0`,
			// And a part of the matches that is neither few nor all.
			`UPDATE passes SET callsign = 'EXB1', type_code = 'A321', min_dist_m = 1500 WHERE id % 4 = 0`,
		} {
			if _, err := d.SQL.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.PackDays(t0.AddDate(1, 0, 0)); err != nil {
			t.Fatal(err)
		}
		filters := idFilters()
		far, high := 300000.0, 12000.0
		filters["far and high"] = PassFilter{MaxDistM: &far, MaxHeightM: &high}
		filters["far"] = PassFilter{MaxDistM: &far}
		filters["one callsign"] = PassFilter{Callsign: "exb"}
		filters["type and callsign"] = PassFilter{Type: "a32", Callsign: "exa"}
		filters["type in time"] = PassFilter{Type: "a321", From: t0, To: t0.Add(50 * 24 * time.Hour)}
		filters["no match"] = PassFilter{Callsign: "exa", Type: "b738"}
		if _, err := d.SQL.Exec(`UPDATE passes SET h200_m = min_height_m, h100_m = min_height_m, h50_m = min_height_m`); err != nil {
			t.Fatal(err)
		}
		for name, f := range filters {
			f.OnlyAlarm = true
			for _, desc := range []bool{true, false} {
				pg := PassPaging{Desc: desc, PerPage: 3000}
				for page := 0; ; page++ {
					got, err := d.ListPasses(bg, f, pg)
					want, err2 := listPassesTwice(d, f, pg)
					if err != nil || err2 != nil {
						t.Fatal(name, err, err2)
					}
					if want.More = want.Total > MaxExactMatches; want.More {
						want.Total = MaxExactMatches
					}
					if (want.Total == 0) != (name == "no match") || got.Total != want.Total || want.Total > 0 && !reflect.DeepEqual(got, want) {
						t.Fatalf("%d %s desc=%v page %d: %d matches (more %v), want %d (more %v), or other rows", n, name, desc, page, got.Total, got.More, want.Total, want.More)
					}
					if pg.After = got.Next; pg.After == nil {
						break
					}
				}
			}
		}
	}
}
