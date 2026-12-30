package acdb

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// dump returns every row of a query as text, NULL as "NULL".
func dump(t *testing.T, path, query string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			if v == nil {
				parts[i] = "NULL"
			} else {
				parts[i] = fmt.Sprint(v)
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

const (
	oldColumns = `SELECT hex, registration, type_code, type_desc, icao_desc, wtc, operator, flags, country,
 status, first_seen_ms, last_seen_ms, fetched_ms FROM aircraft ORDER BY hex`
	newColumns = `SELECT year, military, interesting, pia, ladd, ref_fields FROM aircraft ORDER BY hex`
)

// writeV1 creates aircraft.db as version 1.2.0 left it.
func writeV1(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		migrations[0],
		`INSERT INTO aircraft VALUES
 ('f00001','XX-AAA','A320','AIRBUS A-320','L2J','M','Example Air','00','DE','ok',1000,2000,3000),
 ('f00002','','B738','','L2J','M','','10','','ok',1100,2100,3100),
 ('f00003',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'unknown',1200,2200,3200)`,
		`INSERT INTO aircraft_history VALUES ('f00001','operator','Old Air','Example Air',2500),
 ('f00001','flags','','00',2600)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateFrom120(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	writeV1(t, path)
	rows := dump(t, path, oldColumns)

	open := func() *Lookup {
		l := New(func() string { return path }, func() string { return "" }, time.Hour)
		if err := l.Load(); err != nil {
			t.Fatal(err)
		}
		return l
	}
	shut := func(l *Lookup) {
		if err := l.Close(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	same := func(when, query string, want []string) {
		t.Helper()
		if got := dump(t, path, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", when, got, want)
		}
	}
	empty := "NULL|NULL|NULL|NULL|NULL|NULL"

	l := open()
	if in := l.Peek("f00001"); in.Registration != "XX-AAA" || in.Operator != "Example Air" ||
		in.Year != 0 || in.Military != FlagUnknown || in.RefFields != "" {
		t.Errorf("loaded: %+v", in)
	}
	shut(l)
	same("rows after migration", oldColumns, rows)
	same("history is gone", `SELECT count(*) FROM sqlite_master WHERE name LIKE 'aircraft_history%'`, []string{"0"})
	same("new columns", newColumns, []string{empty, empty, empty})
	same("version", `PRAGMA user_version`, []string{"3"})

	// The new values survive writing, a restart and a later receiver answer.
	l = open()
	l.mu.Lock()
	r := l.cache["f00001"]
	r.Year, r.Military, r.Interesting, r.PIA, r.LADD = 2010, FlagYes, FlagNo, FlagNo, FlagYes
	r.RefFields, r.dirty = "year,military", true
	l.mu.Unlock()
	shut(l)
	filled := []string{"2010|1|0|0|1|year,military", empty, empty}
	same("new values written", newColumns, filled)

	l = open()
	want := l.Peek("f00001")
	if want.Year != 2010 || want.Military != FlagYes || want.Interesting != FlagNo ||
		want.PIA != FlagNo || want.LADD != FlagYes || want.RefFields != "year,military" {
		t.Errorf("after restart: %+v", want)
	}
	l.Offer("f00001", Info{Operator: "New Air"})
	l.Offer("f00002", Info{Operator: "Sample Airways"})
	shut(l)
	same("kept after receiver data", newColumns, filled)
}

// Version 2.0.0 as it was installed: the history that grew with every list goes, the file shrinks, the aircraft stay.
func TestMigrateFrom200(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	writeV1(t, path)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		migrations[1],
		`UPDATE aircraft SET year = 2010, military = 1, ref_fields = 'year,military' WHERE hex = 'f00001'`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200000)
		 INSERT INTO aircraft_history SELECT printf('%06x', i), 'military', '', '0', i FROM n`,
		`PRAGMA user_version = 2`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	before, columns := dump(t, path, oldColumns), dump(t, path, newColumns)
	was, _ := os.Stat(path)
	l := New(func() string { return path }, nil, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	is, err := os.Stat(path)
	if err != nil || is.Size() > 100<<10 || was.Size() < 5<<20 {
		t.Errorf("%d bytes, before %d (%v)", is.Size(), was.Size(), err)
	}
	if !reflect.DeepEqual(dump(t, path, oldColumns), before) || !reflect.DeepEqual(dump(t, path, newColumns), columns) {
		t.Errorf("aircraft changed: %v", dump(t, path, oldColumns))
	}
}

// The country follows from the address, whatever an older version with fewer blocks has stored.
func TestCountryOfOldRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	writeV1(t, path)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO aircraft(hex, country, status) VALUES('4d2535', '', 'ok')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	l := New(func() string { return path }, func() string { return "" }, time.Hour)
	defer l.Close(time.Now())
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	if got := l.Peek("4d2535").Country; got != "MT" {
		t.Errorf("country %q, want MT", got)
	}
}
