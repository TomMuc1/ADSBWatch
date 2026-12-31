package store

import (
	"math/rand"
	"reflect"
	"sort"
	"testing"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/units"
)

// clockDB holds passes and alarms over 15 months, dense around the given times (the clock changes).
func clockDB(t *testing.T, seed int64, now time.Time, dense []time.Time) *DB {
	t.Helper()
	d := statDB(t)
	r := rand.New(rand.NewSource(seed))
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	add := func(ts int64) {
		ein := []any{nil, nil, nil, "mil", "mil?", "gov", "gov?"}[r.Intn(7)]
		enter := ts + r.Int63n(9000)
		res, err := tx.Exec(`INSERT INTO passes(hex, first_ts, last_ts, zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m, einsatz, type_code)
			VALUES (?,?,?,?,?,?,?,?,?)`, string(rune('a'+r.Intn(26)))+string(rune('a'+r.Intn(26))), ts, ts+60000, enter, enter+r.Int63n(90000),
			float64(r.Intn(9000)), float64(r.Intn(12000)), ein, "T"+string(rune('0'+r.Intn(10))))
		if err != nil {
			t.Fatal(err)
		}
		if r.Intn(3) > 0 {
			return
		}
		id, _ := res.LastInsertId()
		for a := 1; a <= 1+r.Intn(3); a++ { // delivery attempts of one alarm
			if _, err := tx.Exec(`INSERT INTO alarms(pass_id, rule_name, ts, hex, attempt, trigger_ts) VALUES (?,?,?,?,?,?)`,
				id, "r", ts+int64(a)*1000, "x", a, ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 4000; i++ {
		add(now.UnixMilli() - r.Int63n(455*86400_000))
	}
	for i := 0; i < 1500; i++ {
		add(now.UnixMilli() - r.Int63n(3*86400_000) + 3600_000) // the last days, a few after now
	}
	for _, c := range dense {
		for i := 0; i < 600; i++ {
			add(c.UnixMilli() - 4*3600_000 + r.Int63n(8*3600_000))
		}
		for _, ms := range []int64{-1, 0, 1, -3600_000, 3600_000, -1800_000, 1800_000, 1800_000 - 1, 3600_000 - 1} {
			add(c.UnixMilli() + ms)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return d
}

// clockCases are zones with whole and half hours and changes of the clocks, with a "now" shortly
// after each change.
var clockCases = []struct {
	zone    string
	changes []time.Time
}{
	{"Europe/Berlin", []time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC), time.Date(2026, 10, 25, 1, 0, 0, 0, time.UTC)}},
	{"Asia/Kolkata", []time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC)}},
	{"Australia/Lord_Howe", []time.Time{time.Date(2026, 4, 4, 15, 0, 0, 0, time.UTC), time.Date(2026, 10, 3, 15, 30, 0, 0, time.UTC)}},
	{"UTC", []time.Time{time.Date(2026, 10, 25, 1, 0, 0, 0, time.UTC)}},
}

// Reading the alarms once and working out the local hour once per hour gives what separate
// reads and a conversion of every pass give.
func TestStatsSameAsEachByItself(t *testing.T) {
	t.Parallel()
	for _, c := range clockCases {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		for k, change := range c.changes {
			now := change.Add(7*time.Hour + 12*time.Minute)
			d := clockDB(t, int64(k+1), now, c.changes)
			for _, rng := range []string{Range24h, Range7d, Range30d, Range90d, Range1y, RangeMax} {
				got, err := d.Stats(bg, now, loc, rng, units.Metric)
				if err != nil {
					t.Fatal(err)
				}
				want := got
				eachByItself(t, d, &want, now, loc, rng)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s %s %s: differs\n got %+v\nwant %+v", c.zone, now, rng, got, want)
				}
				// The same from the packed days.
				if err := d.PackDays(now); err != nil {
					t.Fatal(err)
				}
				if packed, err := d.Stats(bg, now, loc, rng, units.Metric); err != nil || !reflect.DeepEqual(got, packed) {
					t.Errorf("%s %s %s: packed days differ (%v)\n got %+v\nwant %+v", c.zone, now, rng, err, packed, got)
				}
				unpackDays(t, d)
				if got.Total.Passes == 0 || got.Total.Alarms == 0 || got.Busiest == nil || (rng != RangeMax && rng != Range1y) && (got.Prev == nil || got.Prev.Alarms == 0) {
					t.Errorf("%s %s: nothing to compare: %+v %+v", c.zone, rng, got.Total, got.Prev)
				}
			}
		}
	}
}

// eachStatRow reads the overflights as the statistics do.
func eachStatRow(t *testing.T, d *DB, from, to int64, fn func(*statRow)) error {
	t.Helper()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return (&statReader{tx: tx}).each(from, to, fn)
}

// unpackDays makes the statistics read everything from passes again.
func unpackDays(t *testing.T, d *DB) {
	t.Helper()
	if _, err := d.SQL.Exec(`INSERT OR IGNORE INTO pass_dirty SELECT day FROM pass_days`); err != nil {
		t.Fatal(err)
	}
}

// eachByItself sets the figures of s that depend on the alarms and the local time as they were
// worked out before: one read of the alarms per span, one conversion and search per pass.
func eachByItself(t *testing.T, d *DB, s *Stats, now time.Time, loc *time.Location, rng string) {
	t.Helper()
	totals := func(from, to int64) StatTotals {
		f, err := d.Figures(time.UnixMilli(from), time.UnixMilli(to))
		if err != nil {
			t.Fatal(err)
		}
		return StatTotals{f.Passes, f.Aircraft, f.Mil + f.Gov, f.Alarms}
	}
	s.Total = totals(s.From, s.To)
	from, step, back := window(now, time.UnixMilli(s.First), loc, rng)
	if s.Prev != nil {
		shift := func(t time.Time) int64 { return t.In(loc).AddDate(0, 0, -back).UnixMilli() }
		if rng == Range24h {
			shift = func(t time.Time) int64 { return t.Add(-24 * time.Hour).UnixMilli() }
		}
		to := shift(now) + 1
		if s.From < to {
			to = s.From
		}
		p := totals(shift(from), to)
		s.Prev = &p
	}
	lead := 0
	if step == StepDay && rng != Range7d {
		lead = avgDays - 1
	}
	var bounds []int64
	for t := nextStep(from, loc, step, -lead); !t.After(now); t = nextStep(t, loc, step, 1) {
		bounds = append(bounds, t.UnixMilli())
	}
	at := func(ts int64) int { return sort.Search(len(bounds), func(i int) bool { return bounds[i] > ts }) - 1 }
	passes, alarms := make([]int, len(bounds)), make([]int, len(bounds))
	triggers, err := d.alarmTriggers(bounds[0], s.To)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range triggers {
		alarms[at(ts)]++
	}
	var perHour [24]int
	var heat [7][24]int
	hours := map[int64]int{}
	s.Night = 0
	if err := eachStatRow(t, d, bounds[0], s.To, func(r *statRow) {
		i := at(r.ts)
		passes[i]++
		if i < lead {
			return
		}
		l := time.UnixMilli(r.ts).In(loc)
		perHour[l.Hour()]++
		heat[mondayFirst(l.Weekday())][l.Hour()]++
		if l.Hour() >= nightFrom || l.Hour() < nightUntil {
			s.Night++
		}
		hours[stepStart(l, loc, StepHour).UnixMilli()]++
	}); err != nil {
		t.Fatal(err)
	}
	s.Series.Passes, s.Series.Alarms = passes[lead:], alarms[lead:]
	if s.Avg7 != nil {
		mean := func(v []int, had []*float64) []*float64 {
			out := make([]*float64, len(had))
			for i := range had {
				if had[i] == nil {
					continue
				}
				m := float64(sum(v[i:i+avgDays])) / avgDays
				out[i] = &m
			}
			return out
		}
		s.Avg7 = &StatAverages{mean(passes, s.Avg7.Passes), s.Avg7.Missions, mean(alarms, s.Avg7.Alarms)}
	}
	// The divisors do not depend on either: the days from the start on, the weekdays among them.
	start := from
	if f := clock.DayOf(time.UnixMilli(s.First), loc); f.After(start) {
		start = f
	}
	var weekdays [7]int
	days := 0
	for t := clock.DayOf(start, loc); !t.After(now); t = t.AddDate(0, 0, 1) {
		weekdays[mondayFirst(t.Weekday())]++
		days++
	}
	s.PerHour, s.Heat = [24]float64{}, [7][24]float64{}
	for h := range perHour {
		s.PerHour[h] = float64(perHour[h]) / float64(days)
		for w := range heat {
			if weekdays[w] > 0 {
				s.Heat[w][h] = float64(heat[w][h]) / float64(weekdays[w])
			}
		}
	}
	s.Busiest = nil
	for ts, c := range hours {
		if s.Busiest == nil || c > s.Busiest.Count || c == s.Busiest.Count && ts > s.Busiest.TS {
			s.Busiest = &HourCount{ts, c}
		}
	}
	s.summarize()
}

// Where a day has no 00:00 because the clocks go forward then, every step still begins with a day of its own.
func TestStepsWithoutMidnight(t *testing.T) {
	for name, change := range map[string]string{"America/Santiago": "2026-09-06", "America/Havana": "2026-03-08", "Atlantic/Azores": "2026-03-29"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		day, _ := time.Parse("2006-01-02", change)
		for _, after := range []int{0, 1, 5, 40} { // days from the change on
			now := day.AddDate(0, 0, after).Add(18 * time.Hour)
			for _, rng := range []string{Range7d, "30d", Range90d, Range1y, RangeMax} {
				from, step, _ := window(now, now.AddDate(0, 0, -60), loc, rng)
				last := ""
				for n, at := 0, from; !at.After(now); n, at = n+1, nextStep(at, loc, step, 1) {
					date := at.In(loc).Format("2006-01-02")
					if date <= last || at.Add(-time.Second).In(loc).Format("2006-01-02") == date || n > 100 {
						t.Fatalf("%s, %s, %d days after: step %v after %s", name, rng, after, at.In(loc), last)
					}
					last = date
				}
			}
		}
	}
}
