package store

import (
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"adsbwatch/internal/units"
)

// bigDB fills a database with n invented passes spread evenly over the two years before
// end (the same ones on every run): the load for timing the statistics.
func bigDB(t testing.TB, d *DB, n int, end time.Time) {
	t.Helper()
	rnd := rand.New(rand.NewSource(1))
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO passes(hex, callsign, registration, type_code, type_desc, operator, category, first_ts, last_ts,
		zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m, max_height_m, emergency, squawks, position_count, sources, einsatz, einsatz_grund)
		VALUES (?,?,?,?,?,?,'A3',?,?,?,?,?,?,?,?,'1000',?,'ADS-B',?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	alarm, err := tx.Prepare(`INSERT INTO alarms(pass_id, rule_name, ts, status) VALUES (?,'Test',?,'sent')`)
	if err != nil {
		t.Fatal(err)
	}
	start := end.AddDate(0, 0, -729)
	span := end.Sub(start).Milliseconds()
	for i := 0; i < n; i++ {
		ts := start.UnixMilli() + span*int64(i)/int64(n)
		ac := rnd.Intn(12000) // regulars and rare visitors
		if rnd.Intn(2) == 0 {
			ac = rnd.Intn(300)
		}
		dur := int64(20+rnd.Intn(600)) * 1000
		height := 200 + rnd.Float64()*11000
		var mission, why any
		if r := rnd.Intn(100); r < 3 {
			mission, why = []string{"mil", "mil?", "gov"}[r], "invented"
		}
		em := 0
		if rnd.Intn(2000) == 0 {
			em = 1
		}
		res, err := ins.Exec(fmt.Sprintf("%06x", 0x300000+ac), fmt.Sprintf("TST%d", ac), fmt.Sprintf("D-T%04d", ac), "A320",
			fmt.Sprintf("Airbus A%d", 300+ac%60), fmt.Sprintf("Operator %d", ac%150), ts, ts+dur, ts, ts+dur,
			100+rnd.Float64()*40000, height, height+rnd.Float64()*500, em, dur/1000, mission, why)
		if err != nil {
			t.Fatal(err)
		}
		if rnd.Intn(200) == 0 {
			id, _ := res.LastInsertId()
			if _, err := alarm.Exec(id, ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The normal test run checks the generator with few passes. For the timing:
//
//	ADSBWATCH_BIGDB=100000 go test ./internal/store -run BigDB -v
func TestStatsBigDB(t *testing.T) {
	n := 2000
	if v := os.Getenv("ADSBWATCH_BIGDB"); v != "" {
		if _, err := fmt.Sscan(v, &n); err != nil {
			t.Fatal(err)
		}
	}
	d := statDB(t)
	end := at("2026-11-18 12:00")
	bigDB(t, d, n, end)
	for _, rng := range []string{Range24h, Range7d, Range30d, Range90d, Range1y, RangeMax} {
		for run := 1; run <= 2; run++ {
			began := time.Now()
			s, err := d.Stats(bg, end, statLoc, rng, units.Metric)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%-3s run %d: %v for %d of %d passes", rng, run, time.Since(began).Round(time.Millisecond), s.Total.Passes, n)
			if sum(s.Series.Passes) != s.Total.Passes || (rng == RangeMax && s.Total.Passes != n) || (rng == Range1y && s.Prev == nil) {
				t.Errorf("%s: %+v prev %+v", rng, s.Total, s.Prev)
			}
		}
	}
}
