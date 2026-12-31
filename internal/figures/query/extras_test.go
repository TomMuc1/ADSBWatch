package query

import (
	"math"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

func TestDirMedian(t *testing.T) {
	now := base + 86400 + 5*3600
	h := now - 3600
	b := figures.NewBlock(h, figures.Hour)
	b.Messages = 100
	b.Mask.Set(0)
	// Direction 3: bins 0 (10 positions), 1 (10), 4 (20): median in bin 1 at its end = 20 km.
	b.DirHist[figures.DirBin(3, 0)] = 10
	b.DirHist[figures.DirBin(3, 1)] = 10
	b.DirHist[figures.DirBin(3, 4)] = 20
	// Direction 7: one bin 2, linear within it = 25 km.
	b.DirHist[figures.DirBin(7, 2)] = 5
	q := &Q{Src: &fake{hours: []*figures.Block{b}, cs: base}, Now: func() time.Time { return utc(now) }}
	got, err := q.Directions(Range{From: utc(h), To: utc(now)})
	if err != nil {
		t.Fatal(err)
	}
	if got.MedM[3] != 20000 || got.MedM[7] != 25000 {
		t.Errorf("medians %v %v, want 20000 25000", got.MedM[3], got.MedM[7])
	}
	if got.MaxM[3] != 50000 || got.MaxM[7] != 30000 {
		t.Errorf("maxima %v %v, want 50000 30000", got.MaxM[3], got.MaxM[7])
	}
	for s, m := range got.MedM {
		if s != 3 && s != 7 && m != 0 {
			t.Errorf("direction %d: median %v, want none", s, m)
		}
	}
}

func TestReference(t *testing.T) {
	now := base + 10*86400 + 10*3600 + 30*60                       // Thursday 10:30 of the second week
	at := func(day int64) int64 { return now - day*86400 - 30*60 } // 10:00 of day-before
	r := newRows()
	// Messages at 10:00 on the 7 days before: 2/s, 4/s ... 14/s (one minute each); one
	// minute at 10:01 on day 3 with 100/s widens max.
	for d := int64(1); d <= 7; d++ {
		r.minute(at(d), 120*d, nil, 0, -1)
	}
	r.minute(at(3)+60, 6000, nil, 0, -1)
	r.minute(at(0), 1200, nil, 0, -1) // today 10:00: 20/s, not part of the reference
	// 10:00 on the eighth day back: not part of it.
	r.minute(at(8), 60000, nil, 0, -1)
	q := &Q{Src: r.source(nil, now), Now: func() time.Time { return utc(now) }}
	ref, err := q.Reference(Range{From: utc(at(0)), To: utc(at(0) + 15*60)}, Step(15*time.Minute), metrics.Msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(ref) != 1 {
		t.Fatalf("%d points, want 1", len(ref))
	}
	// Per day the 15 min step holds one minute (10:00) with 2d/s: mean 2d; day 3 also a
	// minute with 100/s: mean (6+100)/2 per the minutes with messages.
	want := (2.0 + 4 + (360.0+6000)/120 + 8 + 10 + 12 + 14) / 7
	v := ref[0]
	if v.N != 7 || math.Abs(v.Mean-want) > 1e-9 || v.Min != 2 || v.Max != 100 {
		t.Errorf("ref %+v, want mean %v min 2 max 100 over 7 days", v, want)
	}
	// A step with no value on any day is a gap.
	ref, err = q.Reference(Range{From: utc(at(0) - 3600), To: utc(at(0) - 45*60)}, Step(15*time.Minute), metrics.Msgs)
	if err != nil || len(ref) != 1 || ref[0].N != 0 {
		t.Errorf("gap: %+v %v", ref, err)
	}
}

func TestLive(t *testing.T) {
	m := base + 86400 + 10*3600 // 10:00
	r := newRows()
	r.minute(m, 600, nil, 0, 5)
	q := func(now int64) *Q {
		return &Q{Src: r.source(nil, now), Now: func() time.Time { return utc(now) }}
	}
	keys := []metrics.Key{metrics.Msgs, metrics.Aircraft, metrics.PosADSB}
	// 90 s after the minute began: it is finished, last and recent.
	l, err := q(m + 90).Live(keys)
	if err != nil {
		t.Fatal(err)
	}
	if !l.Recent[metrics.Msgs] || !l.Recent[metrics.Aircraft] || !l.Recent[metrics.PosADSB] {
		t.Errorf("recent %v", l.Recent)
	}
	if l.LastAt.Unix() != m || l.Last[metrics.Msgs] != 10 || l.Last[metrics.Aircraft] != 5 {
		t.Errorf("last %v %v", l.LastAt, l.Last)
	}
	// 3 min after it ended: still the last minute; 4 min after: no more.
	l, _ = q(m + 60 + 170).Live(keys)
	if l.LastAt.Unix() != m {
		t.Errorf("3 min later: last at %v", l.LastAt)
	}
	l, _ = q(m + 60 + 190).Live(keys)
	if !l.LastAt.IsZero() || len(l.Last) != 0 || !l.Recent[metrics.Msgs] {
		t.Errorf("4 min later: last %v %v recent %v", l.LastAt, l.Last, l.Recent)
	}
	// After 6 minutes it is no longer recent.
	l, _ = q(m + 6*60).Live(keys)
	if len(l.Recent) != 0 {
		t.Errorf("6 min later: recent %v", l.Recent)
	}
	// The running minute is recent but not last.
	l, _ = q(m + 30).Live(keys)
	if !l.Recent[metrics.Msgs] || !l.LastAt.IsZero() {
		t.Errorf("running minute: recent %v last %v", l.Recent, l.LastAt)
	}
}

// The minute is over by the clock, but its stored row still waits for the rest: the one before is the last.
func TestLiveIncompleteMinute(t *testing.T) {
	m := base + 86400 + 10*3600
	r := newRows()
	r.minute(m, 600, nil, 0, 5)
	r.minute(m+60, 60, nil, 0, 5) // only its first seconds
	now, unfinished := m+121, m+60
	q := &Q{Src: r.source(nil, now), Now: func() time.Time { return utc(now) }, Unfinished: func() int64 { return unfinished }}
	want := func(at int64, msgs float64) {
		t.Helper()
		l, err := q.Live([]metrics.Key{metrics.Msgs})
		if err != nil || l.LastAt.Unix() != at || l.Last[metrics.Msgs] != msgs {
			t.Errorf("last %v %v %v, want %v at %v", l.LastAt, l.Last, err, msgs, utc(at))
		}
	}
	want(m, 10)
	unfinished = m + 120
	want(m+60, 1)
	unfinished = m + 180 // the clock of the receiver is ahead
	want(m+60, 1)
	unfinished = 0 // not known
	want(m+60, 1)
	now, unfinished = m+181, m+180 // back after a gap: what was before is not the last minute
	if l, err := q.Live([]metrics.Key{metrics.Msgs}); err != nil || !l.LastAt.IsZero() || len(l.Last) != 0 || !l.Recent[metrics.Msgs] {
		t.Errorf("after a gap: %+v %v", l, err)
	}
}

func TestReceptionDays(t *testing.T) {
	cs := base + 86400 + 6*3600     // counting began Tuesday 06:00
	now := base + 5*86400 + 12*3600 // Saturday 12:00
	r := newRows()
	plane := func(ts int64, hexes ...uint32) {
		b := r.hours[figures.Start(ts, figures.Hour)]
		for _, h := range hexes {
			b.Aircraft(h).Grp = figures.ADSB
		}
	}
	tue, thu, fri := base+86400, base+3*86400, base+4*86400
	r.minute(tue+10*3600, 60, nil, 0, 1)
	for m := int64(0); m < 720; m++ { // Thursday: half of the day
		r.minute(thu+m*60, 60, nil, 0, 1)
	}
	for m := int64(0); m < 1440; m++ { // Friday: all but one minute
		if m != 100 {
			r.minute(fri+m*60, 60, nil, 0, 1)
		}
	}
	plane(tue+10*3600, 1, 2)
	plane(thu+3600, 2, 3)
	plane(fri+3600, 3, 4)
	f := r.source(nil, now)
	f.cs = cs
	q := &Q{Src: f, Now: func() time.Time { return utc(now) }}
	rec, err := q.Reception(Range{From: utc(tue + 3*3600), To: utc(now)})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Days) != 5 {
		t.Fatalf("%d days, want 5", len(rec.Days))
	}
	sum := 0
	for i, want := range []int{2, 0, 1, 1, 0} {
		d := rec.Days[i]
		if d.New != want || d.Cut != (i == 0) {
			t.Errorf("day %d: new %d cut %v, want %d %v", i, d.New, d.Cut, want, i == 0)
		}
		sum += d.New
	}
	if sum != rec.Total.Aircraft.Total || sum != 4 {
		t.Errorf("sum of new %d, distinct %d, want 4", sum, rec.Total.Aircraft.Total)
	}
	// Whole days with counting on: Wednesday (service off, 0), Thursday, Friday.
	if rec.AvgDays != 3 || math.Abs(rec.Avg.Aircraft-4.0/3) > 1e-9 || math.Abs(rec.Avg.Messages-(720+1439)*60/3.0) > 1e-9 {
		t.Errorf("avg %d days %+v", rec.AvgDays, rec.Avg)
	}
	// Tuesday counts from 06:00 only; a day with the service off has 0 %; Thursday 50 %,
	// Friday one minute short.
	for i, want := range []struct {
		expected int64
		pct      float64
	}{{1080, 0}, {1440, 0}, {1440, 50}, {1440, 99.9}} {
		if d := rec.Days[i]; d.Expected != want.expected || d.AvailPct() != want.pct {
			t.Errorf("day %d: expected %d pct %v, want %d %v", i, d.Expected, d.AvailPct(), want.expected, want.pct)
		}
	}
	if rec.Days[3].Missing != 1 {
		t.Errorf("Friday missing %d", rec.Days[3].Missing)
	}
	if (Figures{Minutes: 10, Expected: 10}).AvailPct() != 100 || (Figures{}).AvailPct() != 0 {
		t.Error("100.0 only without a missing minute, 0 without counting")
	}
	// A range of whole days from before counting: the day before it is not in the average.
	rec, _ = q.Reception(Range{From: utc(base), To: utc(fri + 86400)})
	if rec.AvgDays != 3 {
		t.Errorf("whole days from before counting: avg days %d, want 3 (Wed, Thu, Fri)", rec.AvgDays)
	}
	if rec.Days[0].Expected != 0 || rec.Days[0].Missing != 0 {
		t.Errorf("day before counting: %+v", rec.Days[0])
	}
}

// One minute without messages is missing in every range, although the running minute and the one in which the
// counting began have messages (SPEC 8: 100.0 only without a missing minute).
func TestAvailabilityOfPartMinutes(t *testing.T) {
	day := int64(1_790_000_000) / 86400 * 86400
	for _, c := range []struct {
		what     string
		cs, now  int64 // seconds of the day
		gap      int64 // minute of the day without messages, -1 = none
		expected int64
		missing  int64
	}{
		{"no gap", 0, 86400 - 25, -1, 1439, 0},
		{"one minute", 0, 86400 - 25, 700, 1439, 1},
		{"at the start of a minute", 0, 86400 - 60, 700, 1439, 1},
		{"at the end of a minute", 0, 86400 - 1, 700, 1439, 1},
		{"the running minute has none yet", 0, 86400 - 25, 1439, 1439, 0},
		{"counting began within a minute", 3600*6 + 30, 86400 - 25, 700, 1440 - 361 - 1, 1},
		{"counting began with a minute", 3600 * 6, 86400 - 25, 700, 1440 - 360 - 1, 1},
		{"the first minute has none", 3600*6 + 50, 86400 - 25, 360, 1440 - 361 - 1, 0},
		{"just begun", 3600*6 + 10, 3600*6 + 40, -1, 0, 0},
	} {
		src := &fake{cs: day + c.cs}
		for h := int64(0); h < 24; h++ {
			b := figures.NewBlock(day+h*3600, figures.Hour)
			for m := int64(0); m < 60; m++ {
				n := h*60 + m
				if n != c.gap && n >= c.cs/60 && n*60 <= c.now {
					b.SetMinute(b.TS + m*60)
					b.Messages += 600
					x := figures.NewBlock(b.TS+m*60, figures.Minute)
					x.SetMinute(x.TS)
					x.Messages = 600
					src.mins = append(src.mins, x)
				}
			}
			if b.Minutes() > 0 {
				src.hours = append(src.hours, b)
			}
		}
		now := time.Unix(day+c.now, 0)
		q := &Q{Src: src, Now: func() time.Time { return now }}
		r, err := q.Reception(Range{From: time.Unix(day, 0), To: now, Loc: time.UTC})
		if err != nil {
			t.Fatal(err)
		}
		if g := r.Total; g.Expected != c.expected || g.Missing != c.missing || g.Minutes != c.expected-c.missing || (g.AvailPct() == 100) != (c.missing == 0 && c.expected > 0) {
			t.Errorf("%s: %d of %d minutes, %d missing, %v %%", c.what, g.Minutes, g.Expected, g.Missing, g.AvailPct())
		}
	}
}
