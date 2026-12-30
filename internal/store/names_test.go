package store

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"adsbwatch/internal/units"
)

// checkNames compares the tables of names and the packed days with what the overflights say.
func checkNames(t *testing.T, d *DB) {
	t.Helper()
	for _, q := range []string{
		`SELECT COUNT(*) FROM passes p WHERE NOT EXISTS (SELECT 1 FROM hexes h WHERE h.hex = p.hex)`,
		`SELECT COUNT(*) FROM hexes h WHERE h.first_ts IS NOT (SELECT MIN(first_ts) FROM passes p WHERE p.hex = h.hex)`,
		`SELECT COUNT(*) FROM passes p JOIN hexes h ON h.hex = p.hex WHERE p.registration <> '' AND h.known & 1 = 0 OR p.operator <> '' AND h.known & 2 = 0`,
		`SELECT COUNT(*) FROM passes WHERE callsign IS NOT NULL AND callsign NOT IN (SELECT value FROM callsigns)`,
		`SELECT COUNT(*) FROM passes WHERE registration IS NOT NULL AND registration NOT IN (SELECT value FROM registrations)`,
		`SELECT COUNT(*) FROM passes WHERE ` + typeExpr + ` NOT IN (SELECT value FROM types)`,
		`SELECT COUNT(*) FROM passes p WHERE NOT EXISTS (SELECT 1 FROM type_hexes x JOIN types t ON t.id = x.type JOIN hexes h ON h.id = x.hex
			WHERE h.hex = p.hex AND t.value = ` + typeExpr + `)`,
		`SELECT COUNT(*) FROM passes WHERE first_ts/86400000 NOT IN (SELECT day FROM pass_days UNION SELECT day FROM pass_dirty)`,
	} {
		if n := count(t, d, q); n != 0 {
			t.Errorf("%d rows: %s", n, q)
		}
	}
	checkLists(t, d)
}

// Schema 12 to 13: the overflights stay, search and statistics give the same before, during and
// after the tables are filled.
func TestMigrationV12ToV13(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v12.db")
	d := openAt(t, p, 12)
	matchingPasses(t, d, 700)
	now := t0.Add(120 * 24 * time.Hour)
	var rows string
	sum := `SELECT group_concat(id || hex || callsign || type_code || first_ts || min_dist_m) FROM (SELECT * FROM passes ORDER BY id)`
	if err := d.SQL.QueryRow(sum).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := d.migrate(migrations, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT COUNT(DISTINCT first_ts/86400000) FROM passes`); n < 2 || n != count(t, d, `SELECT COUNT(*) FROM pass_dirty`) {
		t.Fatalf("%d days waiting", n)
	}
	type answer struct {
		lists map[string]PassList
		stats Stats
	}
	ask := func() answer {
		a := answer{lists: map[string]PassList{}}
		for name, f := range idFilters() {
			l, err := d.ListPasses(bg, f, PassPaging{Desc: true, PerPage: 50})
			if err != nil {
				t.Fatal(name, err)
			}
			a.lists[name] = l
		}
		return a
	}
	first := ask()
	if first.lists["type"].Total != 700 || first.lists["close and low"].Total != 700 {
		t.Fatalf("%d and %d matches", first.lists["type"].Total, first.lists["close and low"].Total)
	}
	for step := 1; step <= len(fillSteps); step++ {
		if err := d.fillNames(step); err != nil {
			t.Fatal(step, err)
		}
		if got := ask(); !reflect.DeepEqual(got, first) {
			t.Fatalf("step %d: other matches", step)
		}
	}
	before := stats(t, d, now.Format("2006-01-02 15:04"), RangeMax)
	for more := true; more; {
		var err error
		if more, err = d.packNext(now.AddDate(1, 0, 0)); err != nil {
			t.Fatal(err)
		}
		if got := stats(t, d, now.Format("2006-01-02 15:04"), RangeMax); !reflect.DeepEqual(got, before) {
			t.Fatal("packing a day changes the statistics")
		}
	}
	checkNames(t, d)
	d.Close()
	// Opened again: filled, and nothing lost.
	var err error
	if d, err = Open(p); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var again string
	if err := d.SQL.QueryRow(sum).Scan(&again); err != nil || again != rows {
		t.Fatalf("overflights changed (%v)", err)
	}
	if !d.filled(len(fillSteps)) || count(t, d, `SELECT COUNT(*) FROM pass_dirty`) != 0 {
		t.Error("not filled after opening")
	}
}

// Whatever changes the overflights, tables and packed days follow: random changes, and after
// each the statistics are those of a database that never packed anything.
func TestNamesFollowChanges(t *testing.T) {
	d := statDB(t)
	now := at("2026-11-18 14:30")
	r := rand.New(rand.NewSource(5))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.SQL.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	ts := func() int64 { return now.UnixMilli() - r.Int63n(40*dayMS) }
	add := func() {
		exec(`INSERT INTO passes(hex, callsign, registration, type_code, type_desc, operator, first_ts, zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m)
			VALUES (?,?,?,?,?,?,?,1000,?,?,?)`, fmt.Sprintf("%06x", r.Intn(60)), fmt.Sprint("CS", r.Intn(50)), fmt.Sprint("D-", r.Intn(30)),
			fmt.Sprint("T", r.Intn(5)), fmt.Sprint("Type ", r.Intn(7)), fmt.Sprint("Op ", r.Intn(4)), ts(), 1000+r.Intn(100000), r.Float64()*1e5, r.Float64()*1e4)
	}
	for i := 0; i < 300; i++ {
		add()
	}
	for round := 0; round < 60; round++ {
		if err := d.PackDays(now); err != nil {
			t.Fatal(err)
		}
		id := 1 + r.Intn(300)
		switch round % 12 {
		case 0:
			exec(`UPDATE passes SET einsatz = 'mil' WHERE id = ?`, id)
		case 1:
			exec(`UPDATE passes SET hex = ? WHERE id = ?`, fmt.Sprintf("%06x", r.Intn(90)), id)
		case 2:
			exec(`UPDATE passes SET first_ts = ? WHERE id = ?`, ts(), id)
		case 3:
			exec(`DELETE FROM passes WHERE id = ?`, id)
		case 4:
			exec(`UPDATE passes SET type_code = ?, type_desc = NULL WHERE id = ?`, fmt.Sprint("N", round), id)
		case 5:
			exec(`UPDATE passes SET operator = NULL, callsign = ?, registration = ? WHERE id = ?`, fmt.Sprint("NEW", round), fmt.Sprint("X-", round), id)
		case 6:
			exec(`UPDATE passes SET zone_inside_ms = ? WHERE id = ?`, r.Int63n(1<<40), id)
		case 7:
			exec(`UPDATE passes SET min_dist_m = ?, min_height_m = NULL WHERE id = ?`, r.Float64()*1e4, id)
		case 8:
			exec(`UPDATE passes SET emergency = 1 WHERE id = ?`, id)
		case 9:
			exec(`UPDATE pass_days SET data = substr(data, 1, length(data)/2) || x'00' || substr(data, length(data)/2+2) WHERE day = (SELECT MIN(day) FROM pass_days)`)
			exec(`UPDATE pass_sums SET data = substr(data, 1, length(data)/2) || x'00' || substr(data, length(data)/2+2) WHERE day = (SELECT MAX(day) FROM pass_sums)`)
		case 10:
			exec(`UPDATE passes SET zone_leave_ts = zone_leave_ts + 1000 WHERE id = ?`, id)
		default:
			add()
		}
		checkNames(t, d)
		for _, f := range []PassFilter{{Type: "t1"}, {Type: "type 3"}, {Type: "e"}, {Hex: "00001"}, {Callsign: "s1"}, {Registration: "-1"},
			{Type: "t2", Callsign: "2"}, {Type: "n"}, {Type: "t1", From: now.AddDate(0, 0, -20)}} {
			pg := PassPaging{Desc: true, PerPage: 20}
			got, err := d.ListPasses(bg, f, pg)
			want, err2 := listPassesTwice(d, f, pg)
			if err != nil || err2 != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d %+v: %v %v, %d matches, want %d", round, f, err, err2, got.Total, want.Total)
			}
		}
		for _, rng := range []string{Range24h, Range30d, RangeMax} {
			got, err := d.Stats(bg, now, statLoc, rng, units.Metric)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.SQL.Exec(`CREATE TABLE kept AS SELECT day FROM pass_dirty`); err != nil {
				t.Fatal(err)
			}
			unpackDays(t, d)
			want, err := d.Stats(bg, now, statLoc, rng, units.Metric)
			if err != nil {
				t.Fatal(err)
			}
			exec(`DELETE FROM pass_dirty`)
			exec(`INSERT INTO pass_dirty SELECT day FROM kept`)
			exec(`DROP TABLE kept`)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d %s: differs\n got %+v\nwant %+v", round, rng, got, want)
			}
		}
	}
}

// The writer fills an older database and packs its days in the background.
func TestWriterPrepares(t *testing.T) {
	w, p := newW(t)
	d := openAt(t, *p, 12)
	matchingPasses(t, d, 300)
	if _, err := d.SQL.Exec(`UPDATE passes SET id = id + 1000000`); err != nil { // not filled while opening
		t.Fatal(err)
	}
	d.Close()
	w.Now = func() time.Time { return t0.Add(500 * 24 * time.Hour) }
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if !w.db.filled(len(fillSteps)) || count(t, w.db, `SELECT COUNT(*) FROM pass_dirty`) != 0 || count(t, w.db, `SELECT COUNT(*) FROM pass_days`) == 0 {
		t.Fatal("not prepared")
	}
	checkNames(t, w.db)
}

// Ending the service does not wait for a long step: it is broken off and done at the next start.
func TestCloseStopsFilling(t *testing.T) {
	w, p := newW(t)
	d := openAt(t, *p, 12)
	matchingPasses(t, d, 300)
	if _, err := d.SQL.Exec(`UPDATE passes SET id = id + 1000000`); err != nil { // not filled while opening
		t.Fatal(err)
	}
	d.Close()
	saved := fillSteps
	defer func() { fillSteps = saved }()
	fillSteps = append([][]string{{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) INSERT INTO pass_dirty SELECT -1 FROM n WHERE i < 0`}}, saved[1:]...)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	began := time.Now()
	addPass(w, 7, "abc777")
	if err := w.Close(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("closing took %v", took)
	}
	w.recalcWG.Wait()
	fillSteps = saved
	d, err := Open(*p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.filled(1) || count(t, d, `SELECT COUNT(*) FROM passes WHERE hex = 'abc777'`) != 1 {
		t.Error("step counted as done, or the last overflight is lost")
	}
}

func TestMiddle(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := 0; n < 60; n++ {
		for k := 0; k < 20; k++ {
			v := make([]int64, n)
			for i := range v {
				v[i] = r.Int63n(int64(1 + k*3))
			}
			below := func(x int64) (lt, le int) {
				for _, y := range v {
					if y < x {
						lt++
					}
					if y <= x {
						le++
					}
				}
				return
			}
			lo, hi, ok := middle(append([]int64{}, v...))
			if ok != (n > 0) {
				t.Fatal(n, ok)
			}
			if n == 0 {
				continue
			}
			if lt, le := below(hi); lt > n/2 || le <= n/2 {
				t.Fatalf("%v: upper %d", v, hi)
			}
			if lt, le := below(lo); lt > (n-1)/2 || le <= (n-1)/2 {
				t.Fatalf("%v: lower %d", v, lo)
			}
		}
	}
}

// Statistics that began before the last step was done do not take its empty flags for the truth.
func TestKnownInSnapshot(t *testing.T) {
	d := openAt(t, filepath.Join(t.TempDir(), "v12.db"), 12)
	if _, err := d.SQL.Exec(`INSERT INTO passes(hex, first_ts, registration) VALUES ('abc001', 1000, 'D-ABCD')`); err != nil {
		t.Fatal(err)
	}
	if err := d.migrate(migrations, nil); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.fillNames(fillTypes - 1); err != nil {
		t.Fatal(err)
	}
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if n, err := knownOf(tx, "abc001"); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if err := d.fillNames(fillTypes); err != nil {
		t.Fatal(err)
	}
	if n, err := knownOf(tx, "abc001"); err != nil || n != 3 {
		t.Fatalf("known %d (%v) in the old snapshot, want 3", n, err)
	}
	tx.Rollback()
	if tx, err = d.SQL.Begin(); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if n, err := knownOf(tx, "abc001"); err != nil || n != 1 {
		t.Fatalf("known %d (%v), want 1", n, err)
	}
}

// The last step goes on in parts: broken off and opened again in between, it gives what one part gives.
func TestFillTypesInParts(t *testing.T) {
	saved := partIDs
	defer func() { partIDs = saved }()
	partIDs = 70
	p := filepath.Join(t.TempDir(), "v12.db")
	d := openAt(t, p, 12)
	matchingPasses(t, d, 300)
	if _, err := d.SQL.Exec(`UPDATE passes SET id = id + 1000000`); err != nil { // not filled while opening
		t.Fatal(err)
	}
	if err := d.migrate(migrations, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`INSERT INTO meta(key, value) VALUES ('names_filled_id', '999900')`); err != nil {
		t.Fatal(err)
	}
	if err := d.fillNames(fillTypes - 1); err != nil {
		t.Fatal(err)
	}
	parts := 0
	for ; !d.filled(fillTypes); parts++ {
		if err := d.fillNext(); err != nil {
			t.Fatal(err)
		}
		if parts == 2 {
			d.Close()
			var err error
			if d, err = Open(p); err != nil {
				t.Fatal(err)
			}
			if _, err := d.SQL.Exec(`INSERT INTO passes(hex, first_ts, type_code, registration) VALUES ('abc001', 1000, 'NEW', 'D-ABCD')`); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer d.Close()
	if parts < 5 {
		t.Errorf("%d parts", parts)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM meta WHERE key = 'names_filled_id'`); n != 0 {
		t.Error("place of the step kept")
	}
	checkNames(t, d)
}

// Schema 15 to 16: days that a test version has packed with the description of the kind of aircraft are packed
// again with the type code; nothing of the overflights changes.
func TestMigrationV15ToV16Types(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v15.db")
	d := openAt(t, path, 15)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for i, x := range [][2]string{{"A320", "L2J"}, {"A306", "L2J"}, {"A320", "Airbus A320"}, {"", "L4J"}, {"", "Some Glider"}, {"", ""}} {
		ts := now.Add(-time.Duration(3+i%2) * 24 * time.Hour).UnixMilli()
		if _, err := d.SQL.Exec(`INSERT INTO passes(hex, type_code, type_desc, first_ts, last_ts) VALUES (?, NULLIF(?,''), NULLIF(?,''), ?, ?)`, fmt.Sprintf("abc%03d", i), x[0], x[1], ts, ts+1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.PackDays(now); err != nil {
		t.Fatal(err)
	}
	const passes = `SELECT id || hex || COALESCE(type_code, '-') || COALESCE(type_desc, '-') || first_ts FROM passes ORDER BY id`
	before := texts(t, d, passes)
	d.Close()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM pass_dirty`); n != 2 || !reflect.DeepEqual(texts(t, d, passes), before) {
		t.Errorf("%d days to pack again, want 2; overflights the same: %v", n, reflect.DeepEqual(texts(t, d, passes), before))
	}
	for _, packed := range []bool{false, true} {
		if packed {
			if err := d.PackDays(now); err != nil {
				t.Fatal(err)
			}
		}
		s, err := d.Stats(bg, now, time.UTC, Range30d, units.Metric)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(s.TopTypes); got != "[{A320 2} {Some Glider 1} {A306 1}]" && got != "[{A320 2} {A306 1} {Some Glider 1}]" {
			t.Errorf("packed %v: %s", packed, got)
		}
	}
}

// Schema 16 to 17: the number of overflights is counted once and then kept, whatever is added or deleted.
func TestMigrationV16ToV17Count(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v16.db")
	d := openAt(t, path, 16)
	exec := func(q string) {
		t.Helper()
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO passes(hex, first_ts) VALUES ('a', 5000), ('b', 3000), ('c', 4000)`)
	// Version 16 did not count.
	exec(`DELETE FROM meta WHERE key = 'pass_count'`)
	exec(fmt.Sprintf(`UPDATE meta SET value = %d WHERE key = 'names_filled'`, fillTypes))
	const passes = `SELECT id || hex || first_ts FROM passes ORDER BY id`
	before := texts(t, d, passes)
	d.Close()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := texts(t, d, passes); !reflect.DeepEqual(got, before) {
		t.Errorf("overflights changed: %v", got)
	}
	check := func(want int, wantFirst int64) {
		t.Helper()
		n, first, err := d.AllPasses()
		if err != nil || n != want || (first == nil) != (want == 0) || first != nil && *first != wantFirst {
			t.Errorf("%d, %v, %v, want %d, %d", n, first, err, want, wantFirst)
		}
		if kept := count(t, d, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'pass_count'`); kept != want {
			t.Errorf("%d kept, want %d", kept, want)
		}
	}
	check(3, 3000)
	exec(`INSERT INTO passes(hex, first_ts) VALUES ('d', 1000), ('e', 9000)`)
	check(5, 1000)
	exec(`DELETE FROM passes WHERE first_ts < 4000`)
	check(3, 4000)
	exec(`DELETE FROM passes`)
	check(0, 0)
	exec(`DELETE FROM meta WHERE key = 'pass_count'`) // not counted yet
	exec(`INSERT INTO passes(hex, first_ts) VALUES ('f', 7000)`)
	if n, _, err := d.AllPasses(); err != nil || n != 1 {
		t.Errorf("without the kept number: %d, %v", n, err)
	}
}
