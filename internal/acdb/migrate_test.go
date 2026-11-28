package acdb

import (
	"database/sql"
	"fmt"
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
	newColumns  = `SELECT year, military, interesting, pia, ladd, ref_fields FROM aircraft ORDER BY hex`
	historyRows = `SELECT * FROM aircraft_history ORDER BY changed_ms`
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
	rows, history := dump(t, path, oldColumns), dump(t, path, historyRows)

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
	same("history after migration", historyRows, history)
	same("new columns", newColumns, []string{empty, empty, empty})
	same("version", `PRAGMA user_version`, []string{"2"})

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
	if got := dump(t, path, historyRows); len(got) != len(history)+2 || !reflect.DeepEqual(got[:len(history)], history) {
		t.Errorf("history: %q", got)
	}
}
