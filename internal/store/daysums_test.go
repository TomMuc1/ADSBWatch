package store

import (
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"adsbwatch/internal/units"
)

// Everything ("max") from the sums of the days is what the single overflights give: distances on and
// next to the limits of bins and fields, every unit system, few and many overflights.
func TestStatsMaxFromSums(t *testing.T) {
	now := at("2026-11-18 14:30")
	for _, c := range []struct {
		n   int
		far float64 // largest distance, m
	}{{1, 5000}, {2, 900}, {3, 400000}, {501, 249.5}, {4000, 12000}, {4001, 320000}} {
		d := statDB(t)
		r := rand.New(rand.NewSource(int64(c.n)))
		tx, err := d.SQL.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < c.n; i++ {
			dist := r.Float64() * c.far
			switch r.Intn(4) {
			case 0:
				dist = math.Round(dist/250) * 250
			case 1:
				dist = math.Round(dist/1852) * 1852
			case 2:
				step := []float64{100, 1609.344, 1852 * 0.1, 5000}[r.Intn(4)]
				dist = math.Nextafter(math.Round(dist/step)*step, float64(r.Intn(2))*1e9)
			}
			var alt any = float64(r.Intn(400)) * 25 * 0.3048
			var far any = dist
			if r.Intn(9) == 0 {
				alt = nil
			}
			if r.Intn(9) == 0 && c.n > 10 {
				far = nil
			}
			ts := now.UnixMilli() - r.Int63n(90*dayMS)
			if _, err := tx.Exec(`INSERT INTO passes(hex, first_ts, zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m, einsatz, emergency, type_code, operator, registration)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`, string(rune('a'+r.Intn(26)))+string(rune('a'+r.Intn(9))), ts, ts, ts+r.Int63n(4000)*500-1000, far, alt,
				[]any{nil, nil, "mil", "gov?"}[r.Intn(4)], r.Intn(20) == 0, "T"+string(rune('0'+r.Intn(10))), []any{nil, "Op", "Other"}[r.Intn(3)],
				[]any{nil, "D-A", "D-B"}[r.Intn(3)]); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := d.PackDays(now); err != nil {
			t.Fatal(err)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM pass_sums`); n == 0 && c.n > 100 {
			t.Fatal("no sums")
		}
		for _, system := range []string{units.Metric, units.Aviation, units.Imperial} {
			for _, zone := range []string{"Europe/Berlin", "Asia/Kathmandu", "UTC"} {
				loc, err := time.LoadLocation(zone)
				if err != nil {
					t.Fatal(err)
				}
				got, ok, err := d.stats(bg, now, loc, RangeMax, system, true)
				want, _, err2 := d.stats(bg, now, loc, RangeMax, system, false)
				if err != nil || err2 != nil || !ok || !reflect.DeepEqual(got, want) {
					t.Fatalf("%d %s %s: %v %v %v\n got %+v\nwant %+v", c.n, system, zone, ok, err, err2, got, want)
				}
			}
		}
		// An overflight after now is not in the range but in the index: the sums cannot serve.
		if _, err := d.SQL.Exec(`INSERT INTO passes(hex, first_ts, min_dist_m) VALUES ('zz', ?, (SELECT MAX(min_dist_m) FROM passes))`, now.UnixMilli()+1000); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := d.stats(bg, now, statLoc, RangeMax, units.Metric, true); ok || err != nil {
			t.Errorf("%d: an overflight in the future went unnoticed (%v)", c.n, err)
		}
	}
}
