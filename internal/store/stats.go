package store

import (
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"

	"adsbwatch/internal/units"
)

// The time ranges of the statistics (SPEC 9).
const (
	Range24h = "24h"
	Range7d  = "7d"
	Range30d = "30d"
	Range90d = "90d"
	Range1y  = "1y"
	RangeMax = "max"
)

// ValidRange reports whether r is a time range of the statistics.
func ValidRange(r string) bool {
	switch r {
	case Range24h, Range7d, Range30d, Range90d, Range1y, RangeMax:
		return true
	}
	return false
}

// The step lengths of the series.
const (
	StepHour  = "hour"
	StepDay   = "day"
	StepWeek  = "week" // Monday to Sunday
	StepMonth = "month"
)

const (
	avgDays    = 7  // length of the running mean
	listLen    = 10 // length of the pass lists
	rankLen    = 8  // length of the rankings
	nightFrom  = 22 // local hours: night is nightFrom to nightUntil-1
	nightUntil = 6
)

// StatSeries holds one value per step for each of the four figures.
type StatSeries struct {
	Passes   []int `json:"passes"`
	Aircraft []int `json:"aircraft"` // different aircraft within the step
	Missions []int `json:"missions"`
	Alarms   []int `json:"alarms"` // passes with an alarm log entry
}

// StatTotals holds the four figures of a whole window.
type StatTotals struct {
	Passes   int `json:"passes"`
	Aircraft int `json:"aircraft"`
	Missions int `json:"missions"`
	Alarms   int `json:"alarms"`
}

// StatAverages is the mean of a day and the six before it; nil where one of these days is
// before the first stored pass. There is none for different aircraft.
type StatAverages struct {
	Passes   []*float64 `json:"passes"`
	Missions []*float64 `json:"missions"`
	Alarms   []*float64 `json:"alarms"`
}

// Distribution counts values in fields of equal width starting at 0. The width is a round
// number in the chosen unit; Width and Median are metres. With Open the last field has no
// upper limit. Median is nil without values.
type Distribution struct {
	Width  float64  `json:"width"`
	Counts []int    `json:"counts"`
	Median *float64 `json:"median"`
	Open   bool     `json:"open"`
}

// HourCount is a calendar hour (its start in ms) with its number of passes.
type HourCount struct {
	TS    int64 `json:"ts"`
	Count int   `json:"count"`
}

// PassDuration is a pass with the time it spent in the zone.
type PassDuration struct {
	Pass    Pass    `json:"pass"`
	Seconds float64 `json:"s"`
}

// NameCount is a ranking entry (aircraft type or operator).
type NameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Regular is a frequently seen aircraft; the texts are its latest non-empty values.
type Regular struct {
	Hex          string `json:"hex"`
	Registration string `json:"registration"`
	Type         string `json:"type"`
	Operator     string `json:"operator"`
	LastTS       int64  `json:"last_ts"`
	Count        int    `json:"count"`
}

// StatLists are the notable passes, up to listLen each.
type StatLists struct {
	Lowest    []Pass `json:"lowest"`    // lowest first
	Nearest   []Pass `json:"nearest"`   // closest first
	Missions  []Pass `json:"missions"`  // newest first, like the following
	Emergency []Pass `json:"emergency"` //
	New       []Pass `json:"new"`       // the first pass of aircraft seen for the first time
}

// Stats are the statistics of SPEC 9 for one time range. Times are UTC Unix milliseconds;
// a pass belongs to the time of its first contact.
type Stats struct {
	From  int64   `json:"from"`
	To    int64   `json:"to"`
	First int64   `json:"first"` // first stored pass of all, 0 without passes
	Step  string  `json:"step"`
	T     []int64 `json:"t"` // start of every step

	Series StatSeries    `json:"series"`
	Avg7   *StatAverages `json:"avg7,omitempty"` // daily steps only, not for 7d
	Total  StatTotals    `json:"total"`
	// Prev is the window of the same length directly before, cut at the same time of day;
	// nil if the stored passes do not reach back that far.
	Prev *StatTotals `json:"prev,omitempty"`
	Mil  int         `json:"mil"` // military missions incl. uncertain ("mil", "mil?")
	Gov  int         `json:"gov"` // government missions incl. uncertain ("gov", "gov?")
	// New counts the aircraft without a pass before From; nil without any older pass.
	New *int `json:"new,omitempty"`

	// Days is the divisor of the averages: the days (for 24h the hours) from From, or from
	// the day of the first pass if that is later, up to and including the current one.
	Days    int            `json:"days"`
	PerHour [24]float64    `json:"per_hour"` // mean per day by local hour
	Heat    [7][24]float64 `json:"heat"`     // mean by weekday (Monday first) and local hour

	Alt  Distribution `json:"alt"`  // flight altitude
	Dist Distribution `json:"dist"` // closest distance

	Busiest   *HourCount    `json:"busiest"` // of equal hours the latest
	Night     int           `json:"night"`
	DurMedian *float64      `json:"dur_median_s"`
	DurMax    *PassDuration `json:"dur_max"`

	TopTypes []NameCount `json:"top_types"`
	TopOps   []NameCount `json:"top_operators"`
	Regulars []Regular   `json:"regulars"`
	Lists    StatLists   `json:"lists"`
}

func startOfDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// stepStart returns the start of the step that contains t.
func stepStart(t time.Time, loc *time.Location, step string) time.Time {
	switch step {
	case StepHour:
		// On the grid of local time: some zones are not whole hours off UTC.
		l := t.In(loc)
		return l.Add(-time.Duration(l.Minute())*time.Minute - time.Duration(l.Second())*time.Second - time.Duration(l.Nanosecond()))
	case StepWeek:
		d := startOfDay(t, loc)
		return d.AddDate(0, 0, -mondayFirst(d.Weekday()))
	case StepMonth:
		y, m, _ := t.In(loc).Date()
		return time.Date(y, m, 1, 0, 0, 0, 0, loc)
	}
	return startOfDay(t, loc)
}

func nextStep(t time.Time, step string, n int) time.Time {
	switch step {
	case StepHour:
		return t.Add(time.Duration(n) * time.Hour)
	case StepWeek:
		return t.AddDate(0, 0, 7*n)
	case StepMonth:
		return t.AddDate(0, n, 0)
	}
	return t.AddDate(0, 0, n)
}

func mondayFirst(w time.Weekday) int { return (int(w) + 6) % 7 }

// window returns the start of a range, its step and the length of the comparison window
// in days (0 = no comparison). first is the first stored pass, zero without one.
func window(now, first time.Time, loc *time.Location, rng string) (from time.Time, step string, back int) {
	today := startOfDay(now, loc)
	switch rng {
	case Range24h:
		return stepStart(now, loc, StepHour).Add(-23 * time.Hour), StepHour, 1
	case Range7d:
		return today.AddDate(0, 0, -6), StepDay, 7
	case Range90d:
		return today.AddDate(0, 0, -89), StepDay, 90
	case Range1y:
		return stepStart(now, loc, StepWeek).AddDate(0, 0, -51*7), StepWeek, 52 * 7
	case RangeMax:
		// At least as wide as "1y", further back if there are older passes.
		from, _, _ = window(now, first, loc, Range1y)
		if first.IsZero() || !first.Before(from) {
			return from, StepWeek, 0
		}
		step = StepWeek
		if startOfDay(first, loc).Before(today.AddDate(-2, 0, 0)) {
			step = StepMonth
		}
		return stepStart(first, loc, step), step, 0
	}
	return today.AddDate(0, 0, -29), StepDay, 30
}

// topList keeps the listLen passes with the smallest values; of equal ones the earlier added.
type topList []topEntry

type topEntry struct {
	id int64
	v  float64
}

func (l *topList) add(id int64, v float64) {
	i := sort.Search(len(*l), func(i int) bool { return (*l)[i].v > v })
	if i >= listLen {
		return
	}
	if len(*l) < listLen {
		*l = append(*l, topEntry{})
	}
	copy((*l)[i+1:], (*l)[i:])
	(*l)[i].id, (*l)[i].v = id, v
}

func (l topList) ids() []int64 {
	out := make([]int64, len(l))
	for i, e := range l {
		out[i] = e.id
	}
	return out
}

// latest keeps the last listLen ids that were added and returns them newest first.
type latest []int64

func (l *latest) add(id int64) {
	if len(*l) == listLen {
		copy(*l, (*l)[1:])
		(*l)[listLen-1] = id
		return
	}
	*l = append(*l, id)
}

func (l latest) ids() []int64 {
	out := make([]int64, len(l))
	for i, id := range l {
		out[len(l)-1-i] = id
	}
	return out
}

// median returns the median of v (which it sorts), nil without values.
func median(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	sort.Float64s(v)
	m := v[len(v)/2]
	if len(v)%2 == 0 {
		m = (m + v[len(v)/2-1]) / 2
	}
	return &m
}

var (
	altWidths  = []float64{50, 100, 250, 500, 1000, 2500, 5000}
	distWidths = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 50}
)

// distribution sorts metric values (metres) into at most fields fields; size is one
// displayed unit in metres.
func distribution(v []float64, size float64, widths []float64, fields int) Distribution {
	r := Distribution{Counts: []int{}, Median: median(v)} // sorts v
	if len(v) == 0 {
		return r
	}
	// The small summand keeps a value on a field limit in the upper field despite rounding.
	field := func(x, w float64) int { return int(math.Max(0, math.Floor(x/size/w+1e-9))) }
	var w float64
	for _, w = range widths {
		if field(v[len(v)-1], w) < fields {
			break
		}
	}
	n := field(v[len(v)-1], w) + 1
	if n > fields {
		n, r.Open = fields, true
	}
	r.Width, r.Counts = w*size, make([]int, n)
	for _, x := range v {
		i := field(x, w)
		if i >= n {
			i = n - 1
		}
		r.Counts[i]++
	}
	return r
}

func ranking(m map[string]int) []NameCount {
	out := make([]NameCount, 0, len(m))
	for n, c := range m {
		out = append(out, NameCount{n, c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > rankLen {
		out = out[:rankLen]
	}
	return out
}

// hexSet returns the first column of a query as a set.
func hexSet(rows *sql.Rows, err error) (map[string]bool, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out[s] = true
	}
	return out, rows.Err()
}

func (d *DB) alarmPasses() (map[int64]bool, error) {
	rows, err := d.SQL.Query(`SELECT DISTINCT pass_id FROM alarms WHERE pass_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// passesByID loads passes with one query.
func (d *DB) passesByID(ids []int64) (map[int64]Pass, error) {
	out := map[int64]Pass{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := d.SQL.Query(`SELECT `+passCols+` FROM passes WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPass(rows)
		if err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	return out, rows.Err()
}

// Stats computes the statistics of a range (see ValidRange; unknown ones count as 30d) with
// calendar steps in loc. system is the unit system the distributions are divided in. It reads
// the passes once and never the positions.
func (d *DB) Stats(now time.Time, loc *time.Location, rng, system string) (Stats, error) {
	s := Stats{To: now.UnixMilli(), TopTypes: []NameCount{}, TopOps: []NameCount{}, Regulars: []Regular{}}
	var firstMS sql.NullInt64
	if err := d.SQL.QueryRow(`SELECT MIN(first_ts) FROM passes`).Scan(&firstMS); err != nil {
		return s, err
	}
	var first time.Time
	if firstMS.Valid {
		first, s.First = time.UnixMilli(firstMS.Int64), firstMS.Int64
	}
	from, step, back := window(now, first, loc, rng)
	s.From, s.Step = from.UnixMilli(), step

	// bounds are the starts of the steps; lead of them lie before from and only feed the
	// running mean.
	lead := 0
	if step == StepDay && rng != Range7d {
		lead = avgDays - 1
	}
	var bounds []int64
	for t := nextStep(from, step, -lead); !t.After(now); t = nextStep(t, step, 1) {
		bounds = append(bounds, t.UnixMilli())
	}
	n := len(bounds) - lead
	s.T = append([]int64{}, bounds[lead:]...)
	raw := StatSeries{make([]int, len(bounds)), make([]int, len(bounds)), make([]int, len(bounds)), make([]int, len(bounds))}

	lower := bounds[0]
	var prevFrom, prevTo int64
	if back > 0 && !first.IsZero() {
		shift := func(t time.Time) time.Time { return t.In(loc).AddDate(0, 0, -back) }
		if rng == Range24h { // hours, so that the windows never overlap when the clocks change
			shift = func(t time.Time) time.Time { return t.Add(-24 * time.Hour) }
		}
		if pf := shift(from); !first.After(pf) {
			s.Prev = &StatTotals{}
			prevFrom, prevTo = pf.UnixMilli(), shift(now).UnixMilli()
			if prevFrom < lower {
				lower = prevFrom
			}
		}
	}

	// Aircraft without an older pass; only meaningful if there are older passes at all.
	var fresh map[string]bool
	if !first.IsZero() && first.Before(from) {
		var err error
		fresh, err = hexSet(d.SQL.Query(`SELECT h.hex FROM (SELECT DISTINCT hex FROM passes WHERE first_ts >= ? AND first_ts <= ?) h
			WHERE NOT EXISTS (SELECT 1 FROM passes o WHERE o.hex = h.hex AND o.first_ts < ?)`, s.From, s.To, s.From))
		if err != nil {
			return s, err
		}
		count := len(fresh)
		s.New = &count
	}
	alarmed, err := d.alarmPasses()
	if err != nil {
		return s, err
	}

	type craft struct {
		step int // the last step it was counted in
		Regular
	}
	var (
		seen                              = map[string]*craft{} // aircraft within the range
		stepSeen                          = map[string]int{}    // before the range: last step of each aircraft
		prevHex                           = map[string]bool{}
		types, ops                        = map[string]int{}, map[string]int{}
		hours                             = map[int64]int{}
		alts, dists, durs                 []float64
		perHour                           [24]int
		heat                              [7][24]int
		lowest, nearest                   topList
		missions, emergencies, firstSight latest
		longest                           int64
		longestS                          = -1.0
	)
	rows, err := d.SQL.Query(`SELECT id, hex, first_ts, zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m, COALESCE(emergency,0),
		COALESCE(einsatz,''), COALESCE(NULLIF(type_desc,''), type_code, ''), COALESCE(operator,''), COALESCE(registration,'')
		FROM passes WHERE first_ts >= ? AND first_ts <= ? ORDER BY first_ts, id`, lower, s.To)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id, ts                int64
			enter, leave          sql.NullInt64
			dist, height          sql.NullFloat64
			em                    int
			hex, ein, typ, op, rg string
		)
		if err := rows.Scan(&id, &hex, &ts, &enter, &leave, &dist, &height, &em, &ein, &typ, &op, &rg); err != nil {
			return s, err
		}
		mil, gov := strings.HasPrefix(ein, "mil"), strings.HasPrefix(ein, "gov")
		alarm := alarmed[id]
		if s.Prev != nil && ts >= prevFrom && ts <= prevTo && ts < s.From {
			s.Prev.Passes++
			prevHex[hex] = true
			if mil || gov {
				s.Prev.Missions++
			}
			if alarm {
				s.Prev.Alarms++
			}
		}
		i := sort.Search(len(bounds), func(i int) bool { return bounds[i] > ts }) - 1
		if i < 0 {
			continue // only part of the comparison window
		}
		raw.Passes[i]++
		if mil || gov {
			raw.Missions[i]++
		}
		if alarm {
			raw.Alarms[i]++
		}
		if i < lead {
			if last, ok := stepSeen[hex]; !ok || last != i {
				stepSeen[hex] = i
				raw.Aircraft[i]++
			}
			continue
		}

		c := seen[hex]
		if c == nil {
			c = &craft{step: -1, Regular: Regular{Hex: hex}}
			seen[hex] = c
			if fresh[hex] {
				firstSight.add(id)
			}
		}
		if c.step != i {
			c.step = i
			raw.Aircraft[i]++
		}
		c.Count++
		c.LastTS = ts
		for _, v := range []struct {
			v  string
			to *string
		}{{rg, &c.Registration}, {typ, &c.Type}, {op, &c.Operator}} {
			if v.v != "" {
				*v.to = v.v
			}
		}

		s.Total.Passes++
		switch {
		case mil:
			s.Mil++
			s.Total.Missions++
			missions.add(id)
		case gov:
			s.Gov++
			s.Total.Missions++
			missions.add(id)
		}
		if alarm {
			s.Total.Alarms++
		}
		if em != 0 {
			emergencies.add(id)
		}
		if typ != "" {
			types[typ]++
		}
		if op != "" {
			ops[op]++
		}

		t := time.UnixMilli(ts).In(loc)
		h := t.Hour()
		perHour[h]++
		heat[mondayFirst(t.Weekday())][h]++
		if h >= nightFrom || h < nightUntil {
			s.Night++
		}
		hours[stepStart(t, loc, StepHour).UnixMilli()]++
		if height.Valid {
			alts = append(alts, height.Float64)
			lowest.add(id, height.Float64)
		}
		if dist.Valid {
			dists = append(dists, dist.Float64)
			nearest.add(id, dist.Float64)
		}
		if enter.Valid && leave.Valid {
			sec := float64(leave.Int64-enter.Int64) / 1000
			durs = append(durs, sec)
			if sec >= longestS {
				longest, longestS = id, sec
			}
		}
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	rows.Close()

	s.Total.Aircraft = len(seen)
	if s.Prev != nil {
		s.Prev.Aircraft = len(prevHex)
	}
	s.Series = StatSeries{raw.Passes[lead:], raw.Aircraft[lead:], raw.Missions[lead:], raw.Alarms[lead:]}

	var firstDay time.Time
	if !first.IsZero() && !first.After(now) {
		firstDay = startOfDay(first, loc)
	}
	if lead > 0 {
		mean := func(v []int) []*float64 {
			out := make([]*float64, n)
			for i := range out {
				if firstDay.IsZero() || time.UnixMilli(bounds[i]).Before(firstDay) {
					continue // bounds[i] is the oldest of the seven days
				}
				sum := 0
				for _, x := range v[i : i+avgDays] {
					sum += x
				}
				m := float64(sum) / avgDays
				out[i] = &m
			}
			return out
		}
		s.Avg7 = &StatAverages{mean(raw.Passes), mean(raw.Missions), mean(raw.Alarms)}
	}

	// The divisors of the averages.
	if !firstDay.IsZero() {
		start := from
		if firstDay.After(start) {
			start = firstDay
		}
		var weekdays [7]int
		days := 0
		for t := startOfDay(start, loc); !t.After(now); t = t.AddDate(0, 0, 1) {
			weekdays[mondayFirst(t.Weekday())]++
			days++
		}
		s.Days = days
		if step == StepHour {
			s.Days = 0
			for t := stepStart(start, loc, StepHour); !t.After(now); t = t.Add(time.Hour) {
				s.Days++
			}
		}
		for h := range perHour {
			s.PerHour[h] = float64(perHour[h]) / float64(days)
			for w := range heat {
				if weekdays[w] > 0 {
					s.Heat[w][h] = float64(heat[w][h]) / float64(weekdays[w])
				}
			}
		}
	}

	s.Alt = distribution(alts, units.Size(system, "alt"), altWidths, 12)
	// The base unit of distances in package units is km.
	s.Dist = distribution(dists, 1000*units.Size(system, "dist"), distWidths, 10)
	s.DurMedian = median(durs)
	for ts, c := range hours {
		if s.Busiest == nil || c > s.Busiest.Count || (c == s.Busiest.Count && ts > s.Busiest.TS) {
			s.Busiest = &HourCount{ts, c}
		}
	}

	s.TopTypes, s.TopOps = ranking(types), ranking(ops)
	regs := make([]Regular, 0, len(seen))
	for _, c := range seen {
		regs = append(regs, c.Regular)
	}
	sort.Slice(regs, func(i, j int) bool {
		a, b := regs[i], regs[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.LastTS != b.LastTS {
			return a.LastTS > b.LastTS
		}
		return a.Hex < b.Hex
	})
	if len(regs) > rankLen {
		regs = regs[:rankLen]
	}
	s.Regulars = regs

	lists := []struct {
		ids []int64
		to  *[]Pass
	}{
		{lowest.ids(), &s.Lists.Lowest}, {nearest.ids(), &s.Lists.Nearest}, {missions.ids(), &s.Lists.Missions},
		{emergencies.ids(), &s.Lists.Emergency}, {firstSight.ids(), &s.Lists.New},
	}
	var want []int64
	for _, l := range lists {
		want = append(want, l.ids...)
	}
	if longestS >= 0 {
		want = append(want, longest)
	}
	byID, err := d.passesByID(want)
	if err != nil {
		return s, err
	}
	for _, l := range lists {
		*l.to = []Pass{}
		for _, id := range l.ids {
			if p, ok := byID[id]; ok {
				*l.to = append(*l.to, p)
			}
		}
	}
	if p, ok := byID[longest]; ok && longestS >= 0 {
		s.DurMax = &PassDuration{p, longestS}
	}
	return s, nil
}
