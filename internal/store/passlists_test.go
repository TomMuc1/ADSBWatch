package store

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// checkLists compares the lists of all valid days with the overflights and returns how many there are.
func checkLists(t *testing.T, d *DB) int {
	t.Helper()
	rows, err := d.SQL.Query(`SELECT day, data FROM pass_lists WHERE day NOT IN (SELECT day FROM pass_dirty)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var day int64
		var data []byte
		if err := rows.Scan(&day, &data); err != nil {
			t.Fatal(err)
		}
		n++
		l, ok := openDayList(data)
		if !ok {
			t.Errorf("list of day %d does not open", day)
			continue
		}
		got := []string{}
		for i := 0; i < l.n; i++ {
			got = append(got, fmt.Sprint(day*dayMS+l.ts.at(i), " ", l.minID+l.id.at(i), " ", l.typ.at(i), " ", l.call.at(i)))
		}
		want := texts(t, d, fmt.Sprintf(`SELECT p.first_ts || ' ' || p.id || ' ' || t.id || ' ' || COALESCE(c.id, 0) FROM passes p
			JOIN types t ON t.value = COALESCE(p.type_code,'') || char(31) || COALESCE(p.type_desc,'')
			LEFT JOIN callsigns c ON c.value = p.callsign WHERE p.first_ts/86400000 = %d ORDER BY p.first_ts, p.id`, day))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("list of day %d differs: %d entries, want %d", day, len(got), len(want))
		}
	}
	return n
}

// texts returns the only column of a query.
func texts(t *testing.T, d *DB, q string) []string {
	t.Helper()
	rows, err := d.SQL.Query(q)
	if err != nil {
		t.Fatal(q, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// packAsV14 packs the waiting days but one as schema 14 did: without lists.
func packAsV14(t *testing.T, d *DB) {
	t.Helper()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for {
		var day, left int64
		if err := tx.QueryRow(`SELECT MIN(day), COUNT(*) FROM pass_dirty`).Scan(&day, &left); err != nil {
			t.Fatal(err)
		}
		if left == 1 {
			break
		}
		s := statReader{tx: tx}
		var rows []statRow
		if err := s.eachStored(day*dayMS, (day+1)*dayMS, func(r *statRow) { rows = append(rows, *r) }); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO pass_days(day, data) VALUES (?, ?)`, day, sealDayBlock(rows, day*dayMS, s.types.list, s.ops.list)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`DELETE FROM pass_dirty WHERE day = ?`, day); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// passesOnDays adds 20 overflights a day on days days, some without callsign or type and some at the
// same time; the ids do not follow the time and are too large to be filled while opening.
func passesOnDays(t *testing.T, d *DB, days int) {
	t.Helper()
	for i := 0; i < days*20; i++ {
		if _, err := d.SQL.Exec(`INSERT INTO passes(id, hex, callsign, type_code, type_desc, first_ts) VALUES (?, ?, NULLIF(?, 'CS0'), NULLIF(?, 'T0'), ?, ?)`,
			1000000+(i*7)%(days*20), fmt.Sprintf("%06x", i%37), fmt.Sprint("CS", i%9), fmt.Sprint("T", i%5), fmt.Sprint("Type ", i%3),
			t0.UnixMilli()+int64(i/20)*dayMS+int64(i%20/2)*1000); err != nil {
			t.Fatal(err)
		}
	}
}

// Schema 14 to 15, however far the tables of names were filled: overflights and packed days stay, the
// numbers of the callsigns never change, and the missing lists follow, the newest first, also after a break.
func TestMigrationV14ToV15(t *testing.T) {
	const days = 25
	now := t0.AddDate(1, 0, 0)
	for step := 0; step <= len(fillSteps); step++ {
		p := filepath.Join(t.TempDir(), "v14.db")
		d := openAt(t, p, 12)
		passesOnDays(t, d, days)
		if err := d.migrate(migrations[:14], nil); err != nil {
			t.Fatal(err)
		}
		if err := d.fillNames(step); err != nil {
			t.Fatal(step, err)
		}
		// A new overflight brings its callsign by the trigger, filled or not.
		if _, err := d.SQL.Exec(`INSERT INTO passes(hex, callsign, first_ts) VALUES ('abc001', 'NEW1', ?)`, t0.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if step == len(fillSteps) {
			packAsV14(t, d)
		}
		const (
			passes = `SELECT id || hex || COALESCE(callsign, '-') || COALESCE(type_code, '-') || COALESCE(type_desc, '-') || first_ts FROM passes ORDER BY id`
			packed = `SELECT day || hex(data) FROM pass_days ORDER BY day`
			dirty  = `SELECT day FROM pass_dirty ORDER BY day`
			calls  = `SELECT value FROM callsigns ORDER BY value`
			ids    = `SELECT id || value FROM callsigns WHERE id <= %d ORDER BY id`
		)
		before := [][]string{texts(t, d, passes), texts(t, d, packed), texts(t, d, dirty), texts(t, d, calls)}
		d.Close()
		open15 := func() *DB {
			d := openAt(t, p, 15)
			if err := d.loadNames(); err != nil {
				t.Fatal(err)
			}
			return d
		}
		d = open15()
		if v, _ := d.Version(); v != 15 || d.filled(len(fillSteps)) != (step == len(fillSteps)) {
			t.Fatalf("step %d: version %d, %d steps filled", step, v, d.names.done.Load())
		}
		if after := [][]string{texts(t, d, passes), texts(t, d, packed), texts(t, d, dirty), texts(t, d, calls)}; !reflect.DeepEqual(after, before) {
			t.Fatalf("step %d: the migration changed something", step)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM pass_lists`); n != 0 {
			t.Errorf("%d lists after the migration", n)
		}
		n := count(t, d, `SELECT COUNT(*) FROM callsigns`)
		numbers := texts(t, d, fmt.Sprintf(ids, n))
		if step == len(fillSteps) {
			// The waiting day, the sums and four more lists, then a break.
			for count(t, d, `SELECT COUNT(*) FROM pass_lists`) < 5 {
				if more, err := d.packNext(now); err != nil || !more {
					t.Fatal(more, err)
				}
			}
			newest := `SELECT day FROM pass_days ORDER BY day DESC LIMIT 5`
			if got := texts(t, d, `SELECT day FROM pass_lists ORDER BY day DESC`); !reflect.DeepEqual(got, texts(t, d, newest)) {
				t.Errorf("lists of the days %v first", got)
			}
			d.Close()
			d = open15()
		}
		if err := d.PackDays(now); err != nil {
			t.Fatal(err)
		}
		if n := checkLists(t, d); n != days {
			t.Errorf("step %d: %d lists, want %d", step, n, days)
		}
		if got := texts(t, d, fmt.Sprintf(ids, n)); !reflect.DeepEqual(got, numbers) {
			t.Errorf("step %d: other numbers of the callsigns", step)
		}
		checkNames(t, d)
		d.Close()
	}
}

// From 1.x (schema 8) in one go.
func TestListsFromV8(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v8.db")
	d := openAt(t, p, 8)
	passesOnDays(t, d, 3)
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.PackDays(t0.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if n := checkLists(t, d); n != 3 {
		t.Errorf("%d lists", n)
	}
	checkNames(t, d)
}

// What changes an entry of a list makes its days wait, and packing them again puts it right.
func TestListsFollowChanges(t *testing.T) {
	d := statDB(t)
	passesOnDays(t, d, 4)
	now := t0.AddDate(1, 0, 0)
	day := floorDay(t0.UnixMilli())
	const id = 1000000 // on the first day
	for _, c := range []struct {
		set  string
		days []string
	}{
		{`callsign = 'OTHER'`, []string{fmt.Sprint(day)}},
		{`callsign = NULL`, []string{fmt.Sprint(day)}},
		{`callsign = NULL`, []string{}}, // as before
		{`type_code = 'NEW'`, []string{fmt.Sprint(day)}},
		{`type_desc = NULL`, []string{fmt.Sprint(day)}},
		{`first_ts = first_ts + 500`, []string{fmt.Sprint(day)}},
		{`first_ts = first_ts + 86400000`, []string{fmt.Sprint(day), fmt.Sprint(day + 1)}},
		{`registration = 'D-ABCD'`, []string{}}, // not in the list
	} {
		if err := d.PackDays(now); err != nil {
			t.Fatal(err)
		}
		if n := checkLists(t, d); n != 4 {
			t.Fatalf("before %s: %d lists", c.set, n)
		}
		if _, err := d.SQL.Exec(`UPDATE passes SET `+c.set+` WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if got := texts(t, d, `SELECT day FROM pass_dirty ORDER BY day`); !reflect.DeepEqual(got, c.days) {
			t.Errorf("%s: days %v wait, want %v", c.set, got, c.days)
		}
	}
	// A day without overflights has no list.
	if _, err := d.SQL.Exec(`DELETE FROM passes WHERE first_ts/86400000 = ?`, day); err != nil {
		t.Fatal(err)
	}
	if err := d.PackDays(now); err != nil {
		t.Fatal(err)
	}
	if n := checkLists(t, d); n != 3 || count(t, d, `SELECT COUNT(*) FROM pass_lists`) != 3 {
		t.Errorf("%d lists after the day is gone", n)
	}
}

// A damaged list does not open, whatever is wrong with it.
func TestDayListDamaged(t *testing.T) {
	d := statDB(t)
	passesOnDays(t, d, 1)
	if err := d.PackDays(t0.Add(7 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	var data []byte
	if err := d.SQL.QueryRow(`SELECT data FROM pass_lists`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if _, ok := openDayList(data); !ok {
		t.Fatal("the whole list does not open")
	}
	for i := range data {
		b := append([]byte{}, data...)
		b[i] ^= 0x10
		if _, ok := openDayList(b); ok {
			t.Errorf("byte %d changed: opens", i)
		}
		if _, ok := openDayList(data[:i]); ok {
			t.Errorf("cut to %d bytes: opens", i)
		}
		if i > dayBlockFrame { // cut, but with a checksum that fits
			if _, ok := openDayList(sealFrame(append([]byte{}, data[:i]...), listBlockVer)); ok {
				t.Errorf("cut to %d bytes and sealed: opens", i)
			}
		}
	}
}

// The search over the lists gives what a plain one does: all pages forth and back, beyond the limit of
// the exact count, and the export; also with days that have no valid list, and with too many of them.
func TestSearchByLists(t *testing.T) {
	t.Parallel()
	d := statDB(t)
	const n, days = 22000, 20
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO passes(id, hex, callsign, type_code, type_desc, first_ts) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	start := t0.UnixMilli() - t0.UnixMilli()%dayMS
	r := rand.New(rand.NewSource(3))
	for _, i := range r.Perm(n) {
		// Every aircraft with several types and callsigns; many at the same time, every tenth without a
		// callsign, and day 7 without any overflight.
		day := int64(r.Intn(days))
		if day == 7 {
			day = 8
		}
		var cs, desc any = fmt.Sprint([]string{"EXA", "EXA", "EXA", "OTH"}[r.Intn(4)], r.Intn(300)), "Airbus"
		if r.Intn(10) == 0 {
			cs = nil
		}
		if r.Intn(10) == 0 {
			desc = nil
		}
		if _, err := ins.Exec(i+1, fmt.Sprintf("%06x", r.Intn(500)), cs, []string{"A320", "A320", "A321", "B738"}[r.Intn(4)], desc, start+day*dayMS+int64(r.Intn(8000))*10000); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := d.PackDays(t0.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	at := func(day, ms int64) time.Time { return time.UnixMilli(start + day*dayMS + ms) }
	filters := map[string]PassFilter{
		"many of both": {Type: "a32", Callsign: "exa"}, "type": {Type: "A32"}, "callsign": {Callsign: "exa"}, "fewer": {Type: "a320", Callsign: "oth"},
		"within the days": {Type: "a32", Callsign: "exa", From: at(1, 40_000_000), To: at(17, 30_000_000)},
		"from":            {Callsign: "exa", From: at(3, 1)}, "to": {Type: "a32", To: at(16, 12345)},
		"description": {Type: "airb"}, "nothing in common": {Type: "b738", Callsign: "exa", From: at(500, 0)}, "unknown": {Type: "a32", Callsign: "none"},
	}
	all := func(state string, pages bool, used bool) {
		t.Helper()
		lists := 0
		for name, f := range filters {
			if _, ok, err := onDB(d).listHits(f, nil, true, 1); err != nil {
				t.Fatal(err)
			} else if ok {
				lists++
			}
			for _, desc := range []bool{true, false} {
				want, err := listPassesTwice(d, f, PassPaging{Desc: desc, PerPage: 1 << 30})
				if err != nil {
					t.Fatal(err)
				}
				var got []Pass
				if err := d.ExportPasses(bg, f, desc, func(l []Pass) error { got = append(got, l...); return nil }); err != nil {
					t.Fatal(err)
				}
				if len(got) != len(want.Passes) || len(got) > 0 && !reflect.DeepEqual(got, want.Passes) {
					t.Errorf("%s, %s desc=%v: export of %d, want %d, or another order", state, name, desc, len(got), len(want.Passes))
				}
				pg := PassPaging{Desc: desc, PerPage: 3000}
				check := func() PassList {
					t.Helper()
					l, err := d.ListPasses(bg, f, pg)
					w, err2 := listPassesTwice(d, f, pg)
					if err != nil || err2 != nil {
						t.Fatal(err, err2)
					}
					if w.More = w.Total > MaxExactMatches; w.More {
						w.Total = MaxExactMatches
					}
					if l.Total != w.Total || l.More != w.More || w.Total > 0 && !reflect.DeepEqual(l, w) {
						t.Fatalf("%s, %s %+v: %d matches (more %v), want %d (more %v), or other rows", state, name, pg, l.Total, l.More, w.Total, w.More)
					}
					return l
				}
				l, seen := check(), 0
				for seen = len(l.Passes); pages && l.Next != nil; seen += len(l.Passes) {
					pg.After = l.Next
					l = check()
				}
				if pages && seen != len(want.Passes) {
					t.Errorf("%s, %s: %d rows on all pages, want %d", state, name, seen, len(want.Passes))
				}
				for pg.After = nil; pages && l.Prev != nil; {
					pg.Before = l.Prev
					l = check()
				}
			}
		}
		if used != (lists == len(filters)) {
			t.Errorf("%s: lists used by %d of %d searches", state, lists, len(filters))
		}
	}
	exec := func(q string) {
		t.Helper()
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if l, err := d.ListPasses(bg, filters["many of both"], PassPaging{PerPage: 1}); err != nil || !l.More {
		t.Fatal("not enough overflights to go beyond the limit", err)
	}
	all("all packed", true, true)
	if hits, ok, err := onDB(d).listHits(filters["type"], &PassKey{}, true, 10); hits == nil || len(hits) != 0 || !ok || err != nil {
		t.Errorf("after the last match: %v %v %v", hits, ok, err)
	}
	first := floorDay(start)
	// A changed day at each end and one in the middle, and a damaged list.
	exec(fmt.Sprintf(`UPDATE passes SET callsign = 'EXANEW', type_code = 'A32X' WHERE id %% 50 = 0 AND first_ts/86400000 IN (%d, %d, %d)`, first, first+9, first+days-1))
	exec(fmt.Sprintf(`UPDATE pass_lists SET data = substr(data, 1, 900) || x'0102' || substr(data, 903) WHERE day = %d`, first+4))
	if n := count(t, d, `SELECT COUNT(*) FROM pass_dirty`); n != 3 {
		t.Fatalf("%d days changed", n)
	}
	all("some unlisted", true, true)
	exec(fmt.Sprintf(`DELETE FROM pass_lists WHERE day > %d`, first+10))
	all("half packed", false, false)
	exec(`UPDATE pass_lists SET data = x'01'`)
	all("nothing usable", false, false)
}

// The overflights of a type sorted by distance, all taken from the lists of the days, are those of a plain search: every
// page, both directions, many equal and missing distances, also with changed days.
func TestTypeByDistance(t *testing.T) {
	t.Parallel()
	d := statDB(t)
	const n, perPage = 36000, 1500
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	r := rand.New(rand.NewSource(5))
	for _, i := range r.Perm(n) {
		var dist, height any = float64(r.Intn(40)) * 1000, float64(r.Intn(30)) * 100
		if r.Intn(10) == 0 {
			dist, height = nil, nil
		}
		if _, err := tx.Exec(`INSERT INTO passes(id, hex, callsign, type_code, first_ts, min_dist_m, min_height_m) VALUES (?,?,?,?,?,?,?)`, i+1, fmt.Sprintf("%06x", r.Intn(500)),
			fmt.Sprint("EXA", r.Intn(50)), []string{"C172", "A320", "B738"}[r.Intn(3)], t0.UnixMilli()+int64(i)*50_000, dist, height); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := d.PackDays(t0.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	f := PassFilter{Type: "c172"}
	all := func(state string) {
		t.Helper()
		for _, desc := range []bool{false, true} {
			for page := 0; page < 10; page++ { // the last one is empty
				pg := PassPaging{Sort: "min_dist_m", Desc: desc, PerPage: perPage, Page: page}
				got, err := d.ListPasses(bg, f, pg)
				want, err2 := listPassesTwice(d, f, pg)
				if err != nil || err2 != nil {
					t.Fatal(err, err2)
				}
				if !got.More || got.Total != MaxExactMatches || want.Total <= MaxExactMatches || !reflect.DeepEqual(got.Passes, want.Passes) {
					t.Fatalf("%s, %+v: other rows", state, pg)
				}
			}
		}
	}
	used := func() {
		t.Helper()
		hits, err := onDB(d).allOfType(f)
		if want := count(t, d, `SELECT COUNT(*) FROM passes WHERE type_code = 'C172'`); err != nil || len(hits) != want {
			t.Errorf("%d matches from the lists, want %d, %v", len(hits), want, err)
		}
	}
	used()
	all("all packed")
	if _, err := d.SQL.Exec(`UPDATE passes SET type_code = 'C172', min_dist_m = 500 WHERE id % 3000 < 5`); err != nil {
		t.Fatal(err)
	}
	used()
	all("changed")
}

// The export goes on where the lists end to be usable.
func TestExportListsLost(t *testing.T) {
	d := statDB(t)
	matchingPasses(t, d, 25000)
	if err := d.PackDays(t0.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	f := PassFilter{Type: "a32", Callsign: "exa"}
	want, err := listPassesTwice(d, f, PassPaging{PerPage: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	var got []Pass
	if err := d.ExportPasses(bg, f, false, func(l []Pass) error {
		if got == nil {
			d.names.done.Store(0)
		}
		got = append(got, l...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 25000 || !reflect.DeepEqual(got, want.Passes) {
		t.Errorf("%d overflights, want %d, or another order", len(got), len(want.Passes))
	}
}

// The numbers of a column are looked up alike at every width.
func TestColumnKeep(t *testing.T) {
	for _, max := range []int64{200, 60000, 1 << 20, 1 << 25} {
		r := rand.New(rand.NewSource(max))
		set := make(nameSet, max-max/10) // the largest numbers are beyond it
		for i := range set {
			set[i] = r.Intn(3) == 0
		}
		v := []int64{max - 1, 0}
		for i := 0; i < 500; i++ {
			v = append(v, r.Int63n(max))
		}
		b := appendColumn(nil, v)
		c := numCol{b[len(b)-len(v)*int(b[2]):], int(b[2])}
		got, want := make([]bool, len(v)), make([]bool, len(v))
		for i, x := range v {
			got[i] = i%5 != 0
			want[i] = got[i] && x < int64(len(set)) && set[x]
		}
		c.keep(set, got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("up to %d (%d bytes): differs", max, c.w)
		}
		c.keep(nil, got)
		if !reflect.DeepEqual(got, want) {
			t.Error("no set changes something")
		}
	}
}
