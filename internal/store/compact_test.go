package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/metrics"
)

// hour0 is the start of the synthetic history.
var hour0 = t0.Truncate(time.Hour)

// fillMinutes stores one record per minute in [from, to). msgs is the minute within
// the hour, with minimum one below and maximum one above; noise is never set.
func fillMinutes(t *testing.T, d *DB, from, to time.Time) {
	t.Helper()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for ts := from; ts.Before(to); ts = ts.Add(time.Minute) {
		v := metrics.NoValues()
		m := float32(ts.UTC().Minute())
		v[metrics.Msgs] = metrics.Value{Avg: m, Min: m - 1, Max: m + 1}
		if ts.UTC().Minute()%5 == 0 { // a key most minutes lack
			v[metrics.Gain] = metrics.Value{Avg: 40, Min: 40, Max: 40}
		}
		if _, err := tx.Exec(`INSERT INTO metrics(res, ts, data) VALUES (60, ?, ?)`, ts.UnixMilli(), v.Encode()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func rowsOf(t *testing.T, d *DB, res int) int {
	t.Helper()
	return count(t, d, fmt.Sprintf(`SELECT count(*) FROM metrics WHERE res = %d`, res))
}

func valuesAt(t *testing.T, d *DB, res int, ts time.Time) metrics.Values {
	t.Helper()
	var b []byte
	if err := d.SQL.QueryRow(`SELECT data FROM metrics WHERE res = ? AND ts = ?`, res, ts.UnixMilli()).Scan(&b); err != nil {
		t.Fatalf("res %d at %v: %v", res, ts, err)
	}
	return metrics.Decode(b)
}

func dump(t *testing.T, d *DB) string {
	t.Helper()
	rows, err := d.SQL.Query(`SELECT res, ts, hex(data) FROM metrics ORDER BY res, ts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var res, ts int64
		var data string
		if err := rows.Scan(&res, &ts, &data); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, res, ts, data)
	}
	return b.String()
}

func maintain(t *testing.T, w *Writer, now time.Time) {
	t.Helper()
	if _, err := w.Maintain(now, 0); err != nil {
		t.Fatal(err)
	}
}

func TestCompactFortyDays(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	const day = 24 * time.Hour
	// The history ends half way through an hour.
	end := hour0.Add(40*day + 30*time.Minute)
	now := end.Add(compactGrace)
	fillMinutes(t, w.mdb, hour0, end)
	maintain(t, w, now)

	// Minutes: from the start of the hour 48 hours ago.
	if n, want := rowsOf(t, w.mdb, 60), 48*60+30; n != want {
		t.Errorf("minutes: %d want %d", n, want)
	}
	// 5 minutes: the last 30 days, up to the end of the data.
	first := now.Add(-keep5Min)
	want := 0
	for ts := hour0; ts.Before(end); ts = ts.Add(5 * time.Minute) {
		if !ts.Before(first) {
			want++
		}
	}
	if n := rowsOf(t, w.mdb, res5Min); n != want {
		t.Errorf("5 minutes: %d want %d", n, want)
	}
	// Hours: all complete ones, not the running one.
	if n := rowsOf(t, w.mdb, resHour); n != 40*24 {
		t.Errorf("hours: %d", n)
	}
	h := valuesAt(t, w.mdb, resHour, hour0)
	if h[metrics.Msgs] != (metrics.Value{Avg: 29.5, Min: -1, Max: 60}) || h[metrics.Gain].Avg != 40 || h[metrics.Noise].OK() {
		t.Errorf("hour values: %v %v %v", h[metrics.Msgs], h[metrics.Gain], h[metrics.Noise])
	}
	f := valuesAt(t, w.mdb, res5Min, hour0.Add(39*day+10*time.Minute))
	if f[metrics.Msgs] != (metrics.Value{Avg: 12, Min: 9, Max: 15}) {
		t.Errorf("5 minute values: %v", f[metrics.Msgs])
	}

	before := dump(t, w.mdb)
	maintain(t, w, now)
	if dump(t, w.mdb) != before {
		t.Error("second run changed the records")
	}

	// The running hour is built once it is over, from all its minutes.
	fillMinutes(t, w.mdb, end, hour0.Add(40*day+time.Hour))
	maintain(t, w, hour0.Add(40*day+time.Hour+compactGrace))
	if h := valuesAt(t, w.mdb, resHour, hour0.Add(40*day)); h[metrics.Msgs].Avg != 29.5 {
		t.Errorf("completed hour: %v", h[metrics.Msgs])
	}
}

func TestCompactCatchesUpMissedNights(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	fillMinutes(t, w.mdb, hour0, hour0.Add(3*time.Hour))
	maintain(t, w, hour0.Add(4*time.Hour))
	// Five days without a run, with a gap of two days in the data.
	fillMinutes(t, w.mdb, hour0.Add(3*time.Hour), hour0.Add(24*time.Hour))
	fillMinutes(t, w.mdb, hour0.Add(72*time.Hour), hour0.Add(120*time.Hour))
	maintain(t, w, hour0.Add(121*time.Hour))
	if n := rowsOf(t, w.mdb, resHour); n != 24+48 {
		t.Errorf("hours: %d", n)
	}
	if n := rowsOf(t, w.mdb, res5Min); n != (24+48)*12 {
		t.Errorf("5 minutes: %d", n)
	}
	if n := rowsOf(t, w.mdb, 60); n != 47*60 {
		t.Errorf("minutes: %d", n)
	}
	// Long switched off: everything left is built before the minutes go.
	fillMinutes(t, w.mdb, hour0.Add(200*time.Hour), hour0.Add(201*time.Hour))
	maintain(t, w, hour0.Add(2000*time.Hour))
	if rowsOf(t, w.mdb, resHour) != 24+48+1 || rowsOf(t, w.mdb, res5Min) != 0 || rowsOf(t, w.mdb, 60) != 0 {
		t.Errorf("after a long break: %d %d %d", rowsOf(t, w.mdb, resHour), rowsOf(t, w.mdb, res5Min), rowsOf(t, w.mdb, 60))
	}
}

func TestCompactWaitsForBufferedRecords(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	fillMinutes(t, w.mdb, hour0, hour0.Add(57*time.Minute))
	// Three minutes are still waiting to be written.
	for i := 57; i < 60; i++ {
		r := rec(0, float32(i))
		r.TS = hour0.Add(time.Duration(i) * time.Minute)
		w.AddMetrics(r)
	}
	now := hour0.Add(90 * time.Minute)
	maintain(t, w, now)
	if rowsOf(t, w.mdb, resHour) != 0 || rowsOf(t, w.mdb, res5Min) != 11 {
		t.Fatalf("incomplete periods built: %d hours, %d times 5 minutes", rowsOf(t, w.mdb, resHour), rowsOf(t, w.mdb, res5Min))
	}
	// Even much later the minutes of the unfinished hour stay.
	maintain(t, w, hour0.Add(100*time.Hour))
	if n := rowsOf(t, w.mdb, 60); n != 57 {
		t.Fatalf("minutes deleted too early: %d left", n)
	}
	if err := w.Flush(hour0.Add(101 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	maintain(t, w, hour0.Add(101*time.Hour))
	h := valuesAt(t, w.mdb, resHour, hour0)
	if rowsOf(t, w.mdb, 60) != 0 || h[metrics.Msgs].Max != 59 {
		t.Errorf("after writing: %d minutes, %v", rowsOf(t, w.mdb, 60), h[metrics.Msgs])
	}
}

func TestCompactIgnoresTheFuture(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	// Written while the clock was ahead.
	fillMinutes(t, w.mdb, hour0.Add(1000*time.Hour), hour0.Add(1001*time.Hour))
	fillMinutes(t, w.mdb, hour0, hour0.Add(time.Hour))
	maintain(t, w, hour0.Add(2*time.Hour))
	if rowsOf(t, w.mdb, resHour) != 1 || rowsOf(t, w.mdb, 60) != 120 {
		t.Errorf("%d hours, %d minutes", rowsOf(t, w.mdb, resHour), rowsOf(t, w.mdb, 60))
	}
}

// An hour holding records written by the version before (23 keys) and new ones.
func TestCompactMixesShorterRecords(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	const oldSize = 23 * 12 // bytes of a record without the receiver's device
	for i := 0; i < 60; i++ {
		v := metrics.NoValues()
		v[metrics.Msgs] = metrics.Value{Avg: 10, Min: 10, Max: 10}
		v[metrics.RcvTemp] = metrics.Value{Avg: 50, Min: 48, Max: 52}
		v[metrics.RcvCPU] = metrics.Value{Avg: 20, Min: 15, Max: 25}
		data := v.Encode()
		if i < 30 {
			data = data[:oldSize]
		}
		ts := hour0.Add(time.Duration(i) * time.Minute)
		if _, err := w.mdb.SQL.Exec(`INSERT INTO metrics(res, ts, data) VALUES (60, ?, ?)`, ts.UnixMilli(), data); err != nil {
			t.Fatal(err)
		}
	}
	maintain(t, w, hour0.Add(time.Hour+compactGrace))
	h := valuesAt(t, w.mdb, resHour, hour0)
	if h[metrics.Msgs].Avg != 10 || h[metrics.RcvTemp] != (metrics.Value{Avg: 50, Min: 48, Max: 52}) ||
		h[metrics.RcvCPU] != (metrics.Value{Avg: 20, Min: 15, Max: 25}) {
		t.Errorf("mixed hour: %v %v %v", h[metrics.Msgs], h[metrics.RcvTemp], h[metrics.RcvCPU])
	}
	if old := valuesAt(t, w.mdb, res5Min, hour0); old[metrics.Msgs].Avg != 10 || old[metrics.RcvTemp].OK() || old[metrics.RcvCPU].OK() {
		t.Errorf("old values only: %v %v %v", old[metrics.Msgs], old[metrics.RcvTemp], old[metrics.RcvCPU])
	}
}
