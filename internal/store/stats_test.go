package store

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"adsbwatch/internal/units"
)

var statLoc = func() *time.Location {
	l, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return l
}()

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, statLoc)
	if err != nil {
		panic(err)
	}
	return t
}

func statDB(t *testing.T) *DB {
	d, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// addPass inserts a pass with a first contact at start (local time) and returns its id; set
// is a list of further "column=value" assignments.
func statPass(t *testing.T, d *DB, hex, start string, set ...string) int64 {
	t.Helper()
	ts := at(start).UnixMilli()
	r, err := d.SQL.Exec(`INSERT INTO passes(hex, first_ts, last_ts) VALUES (?,?,?)`, hex, ts, ts+60000)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	if len(set) > 0 {
		if _, err := d.SQL.Exec(`UPDATE passes SET `+strings.Join(set, ",")+` WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func stats(t *testing.T, d *DB, now, rng string) Stats {
	t.Helper()
	s, err := d.Stats(at(now), statLoc, rng, units.Metric)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func local(ms int64) string { return time.UnixMilli(ms).In(statLoc).Format("2006-01-02 15:04 MST") }

func sum(v []int) (n int) {
	for _, x := range v {
		n += x
	}
	return
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestStatsEmpty(t *testing.T) {
	d := statDB(t)
	for rng, n := range map[string]int{Range24h: 24, Range7d: 7, Range30d: 30, Range90d: 90, Range1y: 52, RangeMax: 52} {
		s := stats(t, d, "2026-11-18 14:30", rng)
		if len(s.T) != n || len(s.Series.Passes) != n || len(s.Series.Aircraft) != n || s.Total != (StatTotals{}) || s.First != 0 ||
			s.Prev != nil || s.New != nil || s.Days != 0 || s.Busiest != nil || s.DurMedian != nil || s.DurMax != nil ||
			s.Alt.Median != nil || len(s.Alt.Counts) != 0 || s.PerHour[0] != 0 {
			t.Errorf("%s: %+v", rng, s)
		}
		if s.Avg7 != nil && (len(s.Avg7.Passes) != n || s.Avg7.Passes[n-1] != nil) {
			t.Errorf("%s: avg7 %v", rng, s.Avg7.Passes)
		}
		b, err := json.Marshal(s)
		if err != nil || strings.Contains(string(b), `"lowest":null`) || strings.Contains(string(b), `"top_types":null`) ||
			strings.Contains(string(b), `"regulars":null`) || strings.Contains(string(b), `"counts":null`) {
			t.Errorf("%s: %v %s", rng, err, b)
		}
	}
}

func TestStatsWindowsAndSteps(t *testing.T) {
	d := statDB(t)
	statPass(t, d, "a", "2020-03-15 12:00")
	const now = "2026-11-18 14:30" // a Wednesday
	for _, c := range []struct {
		rng, step, from string
		n               int
		avg             bool
	}{
		{Range24h, StepHour, "2026-11-17 15:00 CET", 24, false},
		{Range7d, StepDay, "2026-11-12 00:00 CET", 7, false},
		{Range30d, StepDay, "2026-10-20 00:00 CEST", 30, true},
		{Range90d, StepDay, "2026-08-21 00:00 CEST", 90, true},
		{Range1y, StepWeek, "2025-11-24 00:00 CET", 52, false},
		{RangeMax, StepMonth, "2020-03-01 00:00 CET", 81, false},
	} {
		s := stats(t, d, now, c.rng)
		if s.Step != c.step || local(s.From) != c.from || len(s.T) != c.n || s.T[0] != s.From || (s.Avg7 != nil) != c.avg || s.To != at(now).UnixMilli() {
			t.Errorf("%s: %s %s %d avg=%v", c.rng, s.Step, local(s.From), len(s.T), s.Avg7 != nil)
		}
		for i, ts := range s.T {
			x := time.UnixMilli(ts).In(statLoc)
			if (c.step != StepHour && (x.Hour() != 0 || x.Minute() != 0)) || (c.step == StepWeek && x.Weekday() != time.Monday) ||
				(c.step == StepMonth && x.Day() != 1) || (i > 0 && ts <= s.T[i-1]) {
				t.Errorf("%s: step %d starts at %s", c.rng, i, local(ts))
				break
			}
		}
	}
}

func TestStatsMaxStep(t *testing.T) {
	for _, c := range []struct{ first, step, from string }{
		{"2026-08-20 23:00", StepWeek, "2025-11-24 00:00 CET"},  // three months: as wide as "1y"
		{"2025-05-18 12:00", StepWeek, "2025-05-12 00:00 CEST"}, // 18 months: from the first pass
		{"2024-11-18 01:00", StepWeek, "2024-11-18 00:00 CET"},  // exactly two years
		{"2023-11-15 12:00", StepMonth, "2023-11-01 00:00 CET"}, // three years
		{"2024-11-17 23:00", StepMonth, "2024-11-01 00:00 CET"}, // longer
	} {
		d := statDB(t)
		statPass(t, d, "a", c.first)
		s := stats(t, d, "2026-11-18 14:30", RangeMax)
		if s.Step != c.step || local(s.From) != c.from || s.Total.Passes != 1 || sum(s.Series.Passes) != 1 || s.Prev != nil || s.New != nil {
			t.Errorf("%s: %s %s %+v", c.first, s.Step, local(s.From), s.Total)
		}
	}
}

func TestStatsClockChange(t *testing.T) {
	d := statDB(t)
	// 2026-03-29 has 23 hours, 2026-10-25 has 25.
	for _, start := range []string{"2026-03-28 23:59", "2026-03-29 00:00", "2026-03-29 23:59", "2026-10-25 00:00", "2026-10-25 23:59", "2026-10-26 00:00"} {
		statPass(t, d, "a", start)
	}
	s := stats(t, d, "2026-03-30 12:00", Range7d)
	if got := s.Series.Passes[4:]; got[0] != 1 || got[1] != 2 || got[2] != 0 {
		t.Errorf("spring: %v", s.Series.Passes)
	}
	s = stats(t, d, "2026-10-26 12:00", Range7d)
	if got := s.Series.Passes[4:]; got[0] != 0 || got[1] != 2 || got[2] != 1 {
		t.Errorf("autumn: %v", s.Series.Passes)
	}
	for _, now := range []string{"2026-03-29 12:00", "2026-10-25 12:00"} {
		s = stats(t, d, now, Range24h)
		if len(s.T) != 24 || s.T[23]-s.T[0] != 23*3600000 {
			t.Errorf("%s: %d steps", now, len(s.T))
		}
	}
}

func TestStatsComparison(t *testing.T) {
	d := statDB(t)
	const now = "2026-11-18 14:30"
	statPass(t, d, "old", "2026-11-05 00:00") // exactly the start of the 7-day comparison
	statPass(t, d, "b", "2026-11-11 14:30")   // the same time of day a week ago: counts
	statPass(t, d, "b", "2026-11-11 14:31")   // later that day: before the range, after the cut
	m := statPass(t, d, "c", "2026-11-08 10:00", "einsatz='gov?'")
	d.SQL.Exec(`INSERT INTO alarms(pass_id, ts) VALUES (?,0),(?,1)`, m, m)
	statPass(t, d, "b", "2026-11-12 00:00")
	statPass(t, d, "n", "2026-11-18 14:00")
	statPass(t, d, "n", "2026-11-18 15:00") // after now
	s := stats(t, d, now, Range7d)
	if s.Prev == nil || *s.Prev != (StatTotals{Passes: 3, Aircraft: 3, Missions: 1, Alarms: 1}) {
		t.Fatalf("prev: %+v", s.Prev)
	}
	if s.Total != (StatTotals{Passes: 2, Aircraft: 2}) || s.New == nil || *s.New != 1 || len(s.Lists.New) != 1 || s.Lists.New[0].Hex != "n" {
		t.Errorf("total %+v new %v %+v", s.Total, s.New, s.Lists.New)
	}
	// The first pass is one minute too late for a comparison of 30 days ...
	if s := stats(t, d, now, Range30d); s.Prev != nil || s.New != nil {
		t.Errorf("30d: %+v %v", s.Prev, s.New)
	}
	d.SQL.Exec(`UPDATE passes SET first_ts = first_ts + 60000 WHERE hex='old'`)
	if s := stats(t, d, now, Range7d); s.Prev != nil || s.New == nil {
		t.Errorf("7d without comparison: %+v %v", s.Prev, s.New)
	}
	// 24 hours: the same 24 hours one day earlier.
	statPass(t, d, "x", "2026-11-16 15:00")
	statPass(t, d, "y", "2026-11-17 14:30")
	statPass(t, d, "z", "2026-11-17 14:31")
	if s := stats(t, d, now, Range24h); s.Prev == nil || s.Prev.Passes != 2 || s.Total.Passes != 1 {
		t.Errorf("24h: %+v %+v", s.Prev, s.Total)
	}
	// A year compares 52 weeks, reaching further back than the running mean.
	statPass(t, d, "w", "2024-11-01 10:00")
	statPass(t, d, "w", "2025-01-01 10:00")
	if s := stats(t, d, now, Range1y); s.Prev == nil || s.Prev.Passes != 1 {
		t.Errorf("1y: %+v", s.Prev)
	}
}

func TestStatsAverages(t *testing.T) {
	d := statDB(t)
	for i := 0; i < 7; i++ {
		statPass(t, d, "a", "2026-11-10 08:00")
	}
	statPass(t, d, "a", "2026-11-16 08:00") // Monday
	statPass(t, d, "b", "2026-11-18 23:00")
	s := stats(t, d, "2026-11-18 23:30", Range30d)
	// Days from the first pass (10th) to today.
	if s.Days != 9 || !near(s.PerHour[8], 8.0/9) || !near(s.PerHour[23], 1.0/9) {
		t.Errorf("days %d per hour %v", s.Days, s.PerHour)
	}
	// Tuesday the 10th and 17th, Monday only the 16th, Wednesday the 11th and 18th.
	if !near(s.Heat[1][8], 3.5) || !near(s.Heat[0][8], 1) || !near(s.Heat[2][23], 0.5) || s.Heat[3][8] != 0 {
		t.Errorf("heat: %v", s.Heat)
	}
	a := s.Avg7.Passes
	n := len(a)
	// The first value is on the 16th: the mean of the 10th to 16th.
	if a[n-4] != nil || a[n-3] == nil || !near(*a[n-3], 8.0/7) || !near(*a[n-2], 1.0/7) || !near(*a[n-1], 2.0/7) {
		t.Errorf("avg7: %v %v %v %v", a[n-4], a[n-3], a[n-2], a[n-1])
	}
	// The mean uses days before the range.
	s = stats(t, d, "2026-12-15 12:00", Range30d)
	if local(s.From) != "2026-11-16 00:00 CET" || s.Avg7.Passes[0] == nil || !near(*s.Avg7.Passes[0], 8.0/7) || s.Total.Passes != 2 {
		t.Errorf("lead: %s %v %+v", local(s.From), s.Avg7.Passes[0], s.Total)
	}
	if s.Days != 30 {
		t.Errorf("days: %d", s.Days)
	}
	s = stats(t, d, "2026-11-10 12:30", Range24h)
	if s.Days != 13 { // 00:00 to 12:00 of the day of the first pass
		t.Errorf("hours: %d", s.Days)
	}
}

func TestStatsFigures(t *testing.T) {
	d := statDB(t)
	span := func(start string, sec int) []string {
		ms := at(start).UnixMilli()
		return []string{"zone_enter_ts=" + strconv.FormatInt(ms, 10), "zone_leave_ts=" + strconv.FormatInt(ms+int64(sec)*1000, 10)}
	}
	with := func(a []string, b ...string) []string { return append(b, a...) }
	p1 := statPass(t, d, "a", "2026-11-15 22:00", with(span("2026-11-15 22:00", 30),
		"registration='D-OLD'", "type_code='B738'", "operator='Op B'", "min_height_m=900", "min_dist_m=2500", "einsatz='mil'")...)
	statPass(t, d, "a", "2026-11-16 05:59", with(span("2026-11-16 05:59", 100),
		"registration='D-NEW'", "type_desc='Airbus A320'", "operator='Op A'", "min_height_m=300", "emergency=1")...)
	statPass(t, d, "a", "2026-11-16 06:00", "min_dist_m=100", "einsatz='mil?'", "zone_enter_ts=1")
	statPass(t, d, "b", "2026-11-16 21:59", with(span("2026-11-16 21:59", 40), "type_code='B738'", "operator='Op B'", "einsatz='gov'", "min_height_m=600")...)
	statPass(t, d, "c", "2026-11-17 10:10")
	statPass(t, d, "c", "2026-11-17 10:50")
	statPass(t, d, "d", "2026-11-16 06:30")
	d.SQL.Exec(`INSERT INTO alarms(pass_id, ts) VALUES (?,0),(NULL,0)`, p1)
	s := stats(t, d, "2026-11-18 12:00", Range7d)
	if s.Total != (StatTotals{Passes: 7, Aircraft: 4, Missions: 3, Alarms: 1}) || s.Mil != 2 || s.Gov != 1 || s.Night != 2 {
		t.Errorf("totals %+v mil %d gov %d night %d", s.Total, s.Mil, s.Gov, s.Night)
	}
	if sum(s.Series.Passes) != 7 || sum(s.Series.Missions) != 3 || sum(s.Series.Alarms) != 1 ||
		s.Series.Aircraft[3] != 1 || s.Series.Aircraft[4] != 3 || s.Series.Aircraft[5] != 1 {
		t.Errorf("series: %+v", s.Series)
	}
	// Two hours with two passes each: the later one wins.
	if s.Busiest == nil || s.Busiest.Count != 2 || local(s.Busiest.TS) != "2026-11-17 10:00 CET" {
		t.Errorf("busiest: %+v", s.Busiest)
	}
	if s.DurMedian == nil || *s.DurMedian != 40 || s.DurMax == nil || s.DurMax.Seconds != 100 || s.DurMax.Pass.Registration != "D-NEW" {
		t.Errorf("duration: %v %+v", s.DurMedian, s.DurMax)
	}
	if len(s.TopTypes) != 2 || s.TopTypes[0] != (NameCount{"B738", 2}) || s.TopTypes[1] != (NameCount{"Airbus A320", 1}) ||
		len(s.TopOps) != 2 || s.TopOps[0] != (NameCount{"Op B", 2}) {
		t.Errorf("rankings: %+v %+v", s.TopTypes, s.TopOps)
	}
	// The latest texts that are not empty; equal counts: the one seen last first.
	want := Regular{Hex: "a", Registration: "D-NEW", Type: "Airbus A320", Operator: "Op A", LastTS: at("2026-11-16 06:00").UnixMilli(), Count: 3}
	if len(s.Regulars) != 4 || s.Regulars[0] != want || s.Regulars[1].Hex != "c" || s.Regulars[2].Hex != "b" {
		t.Errorf("regulars: %+v", s.Regulars)
	}
	hexes := func(p []Pass) string { return strings.Join(ids(p), " ") }
	if hexes(s.Lists.Lowest) != "a b a" || hexes(s.Lists.Nearest) != "a a" || *s.Lists.Nearest[0].MinDistM != 100 ||
		hexes(s.Lists.Missions) != "b a a" || hexes(s.Lists.Emergency) != "a" || len(s.Lists.New) != 0 {
		t.Errorf("lists: %+v", s.Lists)
	}
	if s := stats(t, d, "2026-11-18 12:00", Range24h); s.Total.Passes != 0 {
		t.Errorf("24h: %+v", s.Total)
	}
}

func TestStatsListLimits(t *testing.T) {
	d := statDB(t)
	statPass(t, d, "seen", "2026-01-01 10:00")
	for i := 0; i < 25; i++ {
		hex := "h" + strconv.FormatInt(int64(i), 10)
		min := at("2026-11-17 10:00").Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04")
		statPass(t, d, hex, min, "min_height_m="+strconv.FormatInt(int64(1000+(i*7)%25), 10), "min_dist_m=50", "emergency=1")
		statPass(t, d, "h0", min) // further passes of one aircraft
	}
	statPass(t, d, "seen", "2026-11-17 12:00")
	s := stats(t, d, "2026-11-18 12:00", Range30d)
	l := s.Lists
	if len(l.Lowest) != 10 || *l.Lowest[0].MinHeightM != 1000 || *l.Lowest[9].MinHeightM != 1009 || len(l.Nearest) != 10 || l.Nearest[0].Hex != "h0" ||
		len(l.Emergency) != 10 || l.Emergency[0].Hex != "h24" || l.Emergency[9].Hex != "h15" {
		t.Errorf("lists: %+v", l)
	}
	if s.New == nil || *s.New != 25 || len(l.New) != 10 || l.New[0].Hex != "h24" || l.New[9].Hex != "h15" {
		t.Errorf("new: %v %v", s.New, ids(l.New))
	}
	if len(s.Regulars) != 8 || s.Regulars[0].Hex != "h0" {
		t.Errorf("regulars: %+v", s.Regulars)
	}
}

func TestDistribution(t *testing.T) {
	check := func(name string, got Distribution, width float64, counts []int, median float64, open bool) {
		t.Helper()
		ok := near(got.Width, width) && len(got.Counts) == len(counts) && got.Median != nil && near(*got.Median, median) && got.Open == open
		for i := range counts {
			ok = ok && got.Counts[i] == counts[i]
		}
		if !ok {
			t.Errorf("%s: %+v median %v", name, got, got.Median)
		}
	}
	alt := func(system string, v ...float64) Distribution {
		return distribution(v, units.Size(system, "alt"), altWidths, 12)
	}
	dist := func(system string, v ...float64) Distribution {
		return distribution(v, 1000*units.Size(system, "dist"), distWidths, 10)
	}
	// 599 m fits into twelve fields of 50 m, 600 m does not.
	check("m", alt(units.Metric, 599, -20, 0), 50, []int{2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, 0, false)
	check("m 100", alt(units.Metric, 600, 100), 100, []int{0, 1, 0, 0, 0, 0, 1}, 350, false)
	// 1000 ft = 304.8 m: fields of 100 ft.
	check("ft", alt(units.Aviation, 304.8, 30.48), 0.3048*100, []int{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 1}, 167.64, false)
	check("open", alt(units.Metric, 10, 100000), 5000, []int{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, 50005, true)
	// A value on a limit belongs to the upper field.
	check("km", dist(units.Metric, 300, 999), 0.1*1000, []int{0, 0, 0, 1, 0, 0, 0, 0, 0, 1}, 649.5, false)
	check("mi", dist(units.Imperial, 1609.344), 0.25*1609.344, []int{0, 0, 0, 0, 1}, 1609.344, false)
	check("NM", dist(units.Aviation, 1852*3.5), 0.5*1852, []int{0, 0, 0, 0, 0, 0, 0, 1}, 1852*3.5, false)
}

// Zones half an hour off UTC: the hours start at :00 of local time.
func TestStepStartHalfHourZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	from, step, _ := window(time.Date(2026, 11, 18, 14, 10, 5, 7, time.UTC), time.Time{}, loc, Range24h)
	for i, x := 0, from; i < 24; i, x = i+1, nextStep(x, step, 1) {
		if l := x.In(loc); l.Minute() != 0 || l.Second() != 0 || l.Nanosecond() != 0 {
			t.Fatalf("hour %d starts at %v", i, l)
		}
	}
	if got := from.In(loc).Format("01-02 15:04"); got != "11-17 20:00" {
		t.Errorf("from %s", got)
	}
}
