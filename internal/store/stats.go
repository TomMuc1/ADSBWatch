package store

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"

	"adsbwatch/internal/clock"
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
	Alarms   []int `json:"alarms"` // alarms that fired, by trigger time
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
	// Summary: change to the window before, fewest, most and mean per figure.
	Summary StatSummaries `json:"summary"`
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

// stepStart returns the start of the step that contains t.
func stepStart(t time.Time, loc *time.Location, step string) time.Time {
	switch step {
	case StepHour:
		// On the grid of local time: some zones are not whole hours off UTC.
		l := t.In(loc)
		return l.Add(-time.Duration(l.Minute())*time.Minute - time.Duration(l.Second())*time.Second - time.Duration(l.Nanosecond()))
	case StepWeek:
		return clock.AddDays(t, -mondayFirst(t.In(loc).Weekday()), loc)
	case StepMonth:
		y, m, _ := t.In(loc).Date()
		return clock.DayStart(y, m, 1, loc)
	}
	return clock.DayOf(t, loc)
}

// nextStep returns the start of the step n steps after the one starting at t.
func nextStep(t time.Time, loc *time.Location, step string, n int) time.Time {
	switch step {
	case StepHour:
		return t.Add(time.Duration(n) * time.Hour)
	case StepWeek:
		return clock.AddDays(t, 7*n, loc)
	case StepMonth:
		y, m, _ := t.In(loc).Date()
		return clock.DayStart(y, m+time.Month(n), 1, loc)
	}
	return clock.AddDays(t, n, loc)
}

func mondayFirst(w time.Weekday) int { return (int(w) + 6) % 7 }

// window returns the start of a range, its step and the length of the comparison window
// in days (0 = no comparison). first is the first stored pass, zero without one.
func window(now, first time.Time, loc *time.Location, rng string) (from time.Time, step string, back int) {
	today := clock.DayOf(now, loc)
	switch rng {
	case Range24h:
		return stepStart(now, loc, StepHour).Add(-23 * time.Hour), StepHour, 1
	case Range7d:
		return clock.AddDays(now, -6, loc), StepDay, 7
	case Range90d:
		return clock.AddDays(now, -89, loc), StepDay, 90
	case Range1y:
		return nextStep(stepStart(now, loc, StepWeek), loc, StepWeek, -51), StepWeek, 52 * 7
	case RangeMax:
		// From the oldest pass on, with steps that make a readable number of columns.
		if first.IsZero() || first.After(now) {
			first = now
		}
		step = StepDay
		if day := clock.DayOf(first, loc); day.Before(today.AddDate(-2, 0, 0)) {
			step = StepMonth
		} else if day.Before(clock.AddDays(now, -89, loc)) {
			step = StepWeek
		}
		return stepStart(first, loc, step), step, 0
	}
	return clock.AddDays(now, -29, loc), StepDay, 30
}

// topList keeps the listLen passes with the smallest values; of equal ones the earlier added.
type topList []topEntry

type topEntry struct {
	id int64
	v  float64
}

func (l *topList) add(id int64, v float64) {
	if len(*l) == listLen && v >= (*l)[listLen-1].v {
		return
	}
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

// middle returns the two values in the middle of the sorted v (twice the same one for an odd
// number) without sorting all of it; it changes the order of v. ok is false without values.
func middle[T int64 | float64](v []T) (lo, hi T, ok bool) {
	if len(v) == 0 {
		return lo, hi, false
	}
	k := len(v) / 2
	l, r := 0, len(v)-1
	for l < r { // quickselect: v[k] gets its place, smaller ones before it
		p := v[l+(r-l)/2]
		i, j := l, r
		for i <= j {
			for v[i] < p {
				i++
			}
			for v[j] > p {
				j--
			}
			if i <= j {
				v[i], v[j] = v[j], v[i]
				i++
				j--
			}
		}
		if k <= j {
			r = j
		} else if k >= i {
			l = i
		} else {
			break
		}
	}
	lo, hi = v[k], v[k]
	if len(v)%2 == 0 {
		lo = v[0]
		for _, x := range v[1:k] {
			if x > lo {
				lo = x
			}
		}
	}
	return lo, hi, true
}

// median returns the median of v (whose order it changes), nil without values.
func median(v []float64) *float64 {
	lo, hi, ok := middle(v)
	if !ok {
		return nil
	}
	if len(v)%2 == 0 {
		hi = (hi + lo) / 2
	}
	return &hi
}

var (
	altWidths  = []float64{50, 100, 250, 500, 1000, 2500, 5000}
	distWidths = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 50}
)

// fieldOf returns the field of the width w (in units of size) in which x lies. The small summand keeps a
// value on a field limit in the upper field despite rounding.
func fieldOf(x, size, w float64) int {
	if f := x/size/w + 1e-9; f > 0 {
		return int(f)
	}
	return 0
}

// fieldWidth chooses the width for values up to max and the number of fields; open: the last one has
// no upper limit.
func fieldWidth(max, size float64, widths []float64, fields int) (w float64, n int, open bool) {
	for _, w = range widths {
		if fieldOf(max, size, w) < fields {
			break
		}
	}
	if n = fieldOf(max, size, w) + 1; n > fields {
		return w, fields, true
	}
	return w, n, false
}

// distribution sorts metric values (metres) into at most fields fields; size is one
// displayed unit in metres.
func distribution(v []float64, size float64, widths []float64, fields int) Distribution {
	r := Distribution{Counts: []int{}, Median: median(v)}
	if len(v) == 0 {
		return r
	}
	max := v[0]
	for _, x := range v {
		if x > max {
			max = x
		}
	}
	w, n, open := fieldWidth(max, size, widths, fields)
	r.Width, r.Counts, r.Open = w*size, make([]int, n), open
	for _, x := range v {
		i := fieldOf(x, size, w)
		if i >= n {
			i = n - 1
		}
		r.Counts[i]++
	}
	return r
}

// ranking returns the most frequent names; counts[i] is the number of names[i].
func ranking(counts []int, names []string) []NameCount {
	out := make([]NameCount, 0, len(counts))
	for i, c := range counts {
		if c > 0 {
			out = append(out, NameCount{names[i], c})
		}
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

// newAircraft counts the aircraft whose first pass of all started in [from, to) (ms) and returns
// the ids of the newest listLen of these passes, newest first.
func newAircraft(tx *sql.Tx, from, to int64) (n int, ids []int64, err error) {
	if err = tx.QueryRow(`SELECT COUNT(*) FROM hexes WHERE first_ts >= ? AND first_ts < ?`, from, to).Scan(&n); err != nil {
		return 0, nil, err
	}
	// The limit is the time of the last one shown; of equal times the higher ids come first.
	rows, err := tx.Query(`WITH h AS MATERIALIZED (SELECT hex, first_ts FROM hexes WHERE first_ts < ?2 AND first_ts >= MAX(?1, COALESCE(
			(SELECT first_ts FROM hexes WHERE first_ts >= ?1 AND first_ts < ?2 ORDER BY first_ts DESC LIMIT 1 OFFSET ?3), ?1)))
		SELECT (SELECT MIN(p.id) FROM passes p WHERE p.hex = h.hex AND p.first_ts = h.first_ts) AS id
		FROM h ORDER BY h.first_ts DESC, id DESC LIMIT ?4`, from, to, listLen-1, listLen)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, nil, err
		}
		ids = append(ids, id)
	}
	return n, ids, rows.Err()
}

// knownOf returns hexes.known of an aircraft, 3 (look for both) while the step that fills it is not
// done in the snapshot of tx.
func knownOf(tx *sql.Tx, hex string) (known int, err error) {
	err = tx.QueryRow(`SELECT CASE WHEN CAST((SELECT value FROM meta WHERE key = ?) AS INTEGER) >= ? THEN known ELSE 3 END
		FROM hexes WHERE hex = ?`, metaFill, fillTypes, hex).Scan(&known)
	return known, err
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
// calendar steps in loc. system is the unit system the distributions are divided in. The
// days come packed (passdays.go, daysums.go) as far as they are; the positions are never read. It ends with ctx.
func (d *DB) Stats(ctx context.Context, now time.Time, loc *time.Location, rng, system string) (Stats, error) {
	if rng == RangeMax {
		if s, ok, err := d.stats(ctx, now, loc, rng, system, true); err != nil || ok {
			return s, err
		}
	}
	s, _, err := d.stats(ctx, now, loc, rng, system, false)
	return s, err
}

// stats is Stats; with sums it takes whole days from their sums (daysums.go), for a range that
// holds all overflights. ok is false if that turns out not to be possible.
func (d *DB) stats(ctx context.Context, now time.Time, loc *time.Location, rng, system string, sums bool) (s Stats, ok bool, err error) {
	s = Stats{To: now.UnixMilli(), TopTypes: []NameCount{}, TopOps: []NameCount{}, Regulars: []Regular{}}
	var firstMS sql.NullInt64
	if err := d.SQL.QueryRowContext(ctx, `SELECT MIN(first_ts) FROM passes`).Scan(&firstMS); err != nil {
		return s, false, err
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
	for t := nextStep(from, loc, step, -lead); !t.After(now); t = nextStep(t, loc, step, 1) {
		bounds = append(bounds, t.UnixMilli())
	}
	n := len(bounds) - lead
	s.T = append([]int64{}, bounds[lead:]...)
	raw := StatSeries{make([]int, len(bounds)), make([]int, len(bounds)), make([]int, len(bounds)), make([]int, len(bounds))}

	var prevFrom, prevTo int64
	if back > 0 && !first.IsZero() {
		shift, pf := func(t time.Time) time.Time { return t.In(loc).AddDate(0, 0, -back) }, clock.AddDays(from, -back, loc)
		if rng == Range24h { // hours, so that the windows never overlap when the clocks change
			shift = func(t time.Time) time.Time { return t.Add(-24 * time.Hour) }
			pf = shift(from)
		}
		if !first.After(pf) {
			s.Prev = &StatTotals{}
			prevFrom, prevTo = pf.UnixMilli(), shift(now).UnixMilli()
		}
	}

	if err := d.needHexes(); err != nil {
		return s, false, err
	}
	tx, err := d.SQL.BeginTx(ctx, nil) // reads only: one snapshot for everything read from the overflights
	if err != nil {
		return s, false, err
	}
	defer tx.Rollback()
	var craftMax, stored sql.NullInt64
	// The numbers of overflights go on after old ones were deleted: the highest is only taken until they are counted.
	if err := tx.QueryRow(`SELECT (SELECT MAX(id) FROM hexes), COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key = ?), (SELECT MAX(id) FROM passes))`,
		metaCount).Scan(&craftMax, &stored); err != nil {
		return s, false, err
	}
	read := statReader{tx: tx}
	// Aircraft without an older pass; only meaningful if there are older passes at all.
	var firstSight []int64
	if !first.IsZero() && first.Before(from) {
		count, ids, err := newAircraft(tx, s.From, s.To)
		if err != nil {
			return s, false, err
		}
		s.New, firstSight = &count, ids
	}
	// The alarms are read once, from the earliest time needed: the window before or the lead of
	// the running mean. Totals, comparison and steps all count from this list.
	alarmsFrom := bounds[0]
	if s.Prev != nil && prevFrom < alarmsFrom {
		alarmsFrom = prevFrom
	}
	triggers, err := d.alarmTriggers(alarmsFrom, s.To)
	if err != nil {
		return s, false, err
	}
	alarms := func(from, to int64) int { // those of [from, to)
		before := func(t int64) int {
			return sort.Search(len(triggers), func(i int) bool { return triggers[i] >= t })
		}
		return before(to) - before(from)
	}
	s.Total.Alarms = alarms(s.From, s.To)
	if s.Prev != nil {
		to := prevTo + 1 // the same moment a period ago counts, like "now" itself
		if s.From < to {
			to = s.From
		}
		heard := make([]bool, craftMax.Int64+1)
		err := read.each(prevFrom, to, func(r *statRow) {
			s.Prev.Passes++
			if r.flags&(flagMil|flagGov) != 0 {
				s.Prev.Missions++
			}
			if !heard[r.hex] {
				heard[r.hex] = true
				s.Prev.Aircraft++
			}
		})
		if err != nil {
			return s, false, err
		}
		s.Prev.Alarms = alarms(prevFrom, to)
	}
	for _, t := range triggers {
		if i := sort.Search(len(bounds), func(i int) bool { return bounds[i] > t }) - 1; i >= 0 {
			raw.Alarms[i]++
		}
	}

	type craft struct {
		step   int32 // the last step it was counted in, plus one
		count  int32 // within the range
		lastTS int64 // not with sums
	}
	var (
		crafts                = make([]craft, craftMax.Int64+1) // by hexes.id
		types, ops            []int
		alts, dists           []float64
		distBins              []int // with sums, instead of dists
		durs                  []int64
		perHour               [24]int
		heat                  [7][24]int
		lowest, nearest       topList
		missions, emergencies latest
		longest               int64
		longestMS             = int64(-1)
		i                     = 0 // the running step: the passes come by time
		hour                  = localHour{loc: loc}
		hourCount             HourCount
	)
	// Room for the values of the overflights to expect, so that the lists do not grow in many steps.
	room := stored.Int64
	if all := s.To - s.First; s.First < s.From && all > 0 {
		room = int64(float64(room) * 1.1 * float64(s.To-s.From) / float64(all))
	}
	alts, durs = make([]float64, 0, room), make([]int64, 0, room)
	if !sums {
		dists = make([]float64, 0, room)
	}
	count := func(list *[]int, id int32, n int) {
		if id < 0 {
			return
		}
		for int(id) >= len(*list) {
			*list = append(*list, 0)
		}
		(*list)[id] += n
	}
	// hourDone: the passes come by time, so an hour is complete when the next one begins.
	hourDone := func() {
		if hourCount.Count > 0 && (s.Busiest == nil || hourCount.Count >= s.Busiest.Count) {
			c := hourCount
			s.Busiest = &c
		}
	}
	inHour := func(ts int64, n int) { // n passes at that time
		hour.move(ts)
		h := hour.h
		perHour[h] += n
		heat[hour.weekday][h] += n
		if h >= nightFrom || h < nightUntil {
			s.Night += n
		}
		if hour.start != hourCount.TS || hourCount.Count == 0 {
			hourDone()
			hourCount = HourCount{TS: hour.start}
		}
		hourCount.Count += n
	}
	if sums {
		// A day counts by its sums if no step begins within it.
		read.wantSum = func(start int64) bool {
			at := sort.Search(len(bounds), func(i int) bool { return bounds[i] > start })
			return start >= bounds[0] && start+dayMS <= s.To && (at == len(bounds) || bounds[at] >= start+dayMS)
		}
		read.sum = func(start int64, x *daySum) {
			for i+1 < len(bounds) && bounds[i+1] <= start {
				i++
			}
			raw.Passes[i] += x.n
			raw.Missions[i] += x.mil + x.gov
			s.Total.Passes += x.n
			s.Mil += x.mil
			s.Gov += x.gov
			for k, h := range x.hexes {
				c := &crafts[h]
				if c.step != int32(i+1) {
					c.step = int32(i + 1)
					raw.Aircraft[i]++
				}
				if c.count == 0 {
					s.Total.Aircraft++
				}
				c.count += int32(x.hexN[k])
			}
			for _, id := range x.missions {
				missions.add(id)
			}
			for _, id := range x.emergency {
				emergencies.add(id)
			}
			for k, n := range x.typeN {
				count(&types, x.types[k+1], int(n))
			}
			for k, n := range x.opN {
				count(&ops, x.ops[k+1], int(n))
			}
			for q, n := range x.quarters {
				if n > 0 {
					inHour(start+int64(q)*quarterMS, int(n))
				}
			}
			for k, h := range x.heights {
				for n := x.heightN[k]; n > 0; n-- {
					alts = append(alts, h)
				}
			}
			for b, n := range x.dist {
				if n > 0 {
					count(&distBins, int32(b), int(n))
				}
			}
			for _, e := range x.lowest {
				lowest.add(e.id, e.v)
			}
			for _, e := range x.nearest {
				nearest.add(e.id, e.v)
			}
			durs = append(durs, x.durs...)
			if x.longestMS >= 0 && x.longestMS >= longestMS {
				longest, longestMS = x.longest, x.longestMS
			}
		}
	}
	err = read.each(bounds[0], s.To, func(r *statRow) {
		for i+1 < len(bounds) && bounds[i+1] <= r.ts {
			i++
		}
		mission := r.flags&(flagMil|flagGov) != 0
		raw.Passes[i]++
		if mission {
			raw.Missions[i]++
		}
		c := &crafts[r.hex]
		if c.step != int32(i+1) {
			c.step = int32(i + 1)
			raw.Aircraft[i]++
		}
		if i < lead {
			return
		}
		s.Total.Passes++
		if c.count == 0 {
			s.Total.Aircraft++
		}
		c.count++
		c.lastTS = r.ts
		if r.flags != 0 {
			if r.flags&flagMil != 0 {
				s.Mil++
			}
			if r.flags&flagGov != 0 {
				s.Gov++
			}
			if mission {
				missions.add(r.id)
			}
			if r.flags&flagEmergency != 0 {
				emergencies.add(r.id)
			}
		}
		count(&types, r.typ, 1)
		count(&ops, r.op, 1)

		inHour(r.ts, 1)
		if r.height == r.height { // NaN = none
			alts = append(alts, r.height)
			lowest.add(r.id, r.height)
		}
		if r.dist == r.dist {
			if sums {
				count(&distBins, int32(r.dist/distBinM), 1)
			} else {
				dists = append(dists, r.dist)
			}
			nearest.add(r.id, r.dist)
		}
		// Time in the zone: the stretches inside (from version 2); older passes from the
		// first entry to the last exit.
		if r.dur >= 0 {
			durs = append(durs, r.dur)
			if r.dur >= longestMS {
				longest, longestMS = r.id, r.dur
			}
		}
	})
	if err != nil {
		return s, false, err
	}
	hourDone()
	s.Total.Missions = s.Mil + s.Gov

	s.Series = StatSeries{raw.Passes[lead:], raw.Aircraft[lead:], raw.Missions[lead:], raw.Alarms[lead:]}

	var firstDay time.Time
	if !first.IsZero() && !first.After(now) {
		firstDay = clock.DayOf(first, loc)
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
		for t := clock.DayOf(start, loc); !t.After(now); t = clock.AddDays(t, 1, loc) {
			weekdays[mondayFirst(t.In(loc).Weekday())]++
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
	if sums {
		if s.Dist, ok, err = distributionOfBins(tx, distBins, 1000*units.Size(system, "dist"), distWidths, 10); err != nil || !ok {
			return s, false, err
		}
	} else {
		s.Dist = distribution(dists, 1000*units.Size(system, "dist"), distWidths, 10)
	}
	if lo, hi, ok := middle(durs); ok {
		m := float64(hi) / 1000
		if lo != hi {
			m = (m + float64(lo)/1000) / 2
		}
		s.DurMedian = &m
	}

	s.TopTypes, s.TopOps = ranking(types, read.types.list), ranking(ops, read.ops.list)
	least := int32(1) // the count of the last place
	{
		var places [rankLen]int32
		for id := range crafts {
			for i, n := 0, crafts[id].count; i < rankLen && n > 0; i++ {
				if n > places[i] {
					n, places[i] = places[i], n
				}
			}
		}
		if n := places[rankLen-1]; n > 0 {
			least = n
		}
	}
	var top []Regular
	for id := range crafts {
		c := &crafts[id]
		if c.count < least {
			continue
		}
		if sums {
			if err := tx.QueryRow(`SELECT MAX(first_ts) FROM passes WHERE hex = (SELECT hex FROM hexes WHERE id = ?) AND first_ts >= ? AND first_ts < ?`,
				id, s.From, s.To).Scan(&c.lastTS); err != nil {
				return s, false, err
			}
		}
		if len(top) == rankLen && int(c.count) == top[rankLen-1].Count && c.lastTS < top[rankLen-1].LastTS {
			continue
		}
		r := Regular{Count: int(c.count), LastTS: c.lastTS}
		if err := tx.QueryRow(`SELECT hex FROM hexes WHERE id = ?`, id).Scan(&r.Hex); err != nil {
			return s, false, err
		}
		at := sort.Search(len(top), func(i int) bool {
			t := top[i]
			if t.Count != r.Count {
				return t.Count < r.Count
			}
			if t.LastTS != r.LastTS {
				return t.LastTS < r.LastTS
			}
			return t.Hex > r.Hex
		})
		top = append(top, Regular{})
		copy(top[at+1:], top[at:])
		top[at] = r
		if len(top) > rankLen {
			top = top[:rankLen]
		}
	}
	for i := range top {
		// The latest value that is not empty.
		known, err := knownOf(tx, top[i].Hex)
		if err != nil {
			return s, false, err
		}
		for col, to := range map[string]*string{"registration": &top[i].Registration, statType: &top[i].Type, "operator": &top[i].Operator} {
			if col == "registration" && known&1 == 0 || col == "operator" && known&2 == 0 {
				continue // else all its overflights would be read in vain
			}
			err := tx.QueryRow(`SELECT `+statText(col)+` FROM passes WHERE hex = ? AND first_ts >= ? AND first_ts < ? AND `+statText(col)+` <> ''
				ORDER BY first_ts DESC, id DESC LIMIT 1`, top[i].Hex, s.From, s.To).Scan(to)
			if err != nil && err != sql.ErrNoRows {
				return s, false, err
			}
		}
		s.Regulars = append(s.Regulars, top[i])
	}

	lists := []struct {
		ids []int64
		to  *[]Pass
	}{
		{lowest.ids(), &s.Lists.Lowest}, {nearest.ids(), &s.Lists.Nearest}, {missions.ids(), &s.Lists.Missions},
		{emergencies.ids(), &s.Lists.Emergency}, {firstSight, &s.Lists.New},
	}
	var want []int64
	for _, l := range lists {
		want = append(want, l.ids...)
	}
	if longestMS >= 0 {
		want = append(want, longest)
	}
	byID, err := d.passesByID(want)
	if err != nil {
		return s, false, err
	}
	for _, l := range lists {
		*l.to = []Pass{}
		for _, id := range l.ids {
			if p, ok := byID[id]; ok {
				*l.to = append(*l.to, p)
			}
		}
	}
	if p, ok := byID[longest]; ok && longestMS >= 0 {
		s.DurMax = &PassDuration{p, float64(longestMS) / 1000}
	}
	s.summarize()
	return s, true, nil
}

// localHour is the local hour of one pass after the other. It is worked out once per hour, for
// passes in order of time.
type localHour struct {
	loc        *time.Location
	start      int64 // its start, ms
	h, weekday int   // Monday first
	until      int64 // valid up to here
}

func (l *localHour) move(ts int64) {
	if ts >= l.start && ts < l.until {
		return
	}
	t := time.UnixMilli(ts).In(l.loc)
	s := stepStart(t, l.loc, StepHour)
	l.start, l.h, l.weekday = s.UnixMilli(), t.Hour(), mondayFirst(t.Weekday())
	// The clocks changed within this hour: the next pass is worked out by itself.
	l.until = l.start
	_, off := t.Zone()
	_, first := s.Zone()
	if _, last := s.Add(time.Hour - time.Millisecond).Zone(); first == off && last == off {
		l.until = s.Add(time.Hour).UnixMilli()
	}
}
