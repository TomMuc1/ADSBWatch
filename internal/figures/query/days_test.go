package query

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// dayData is the data of the tests of the rows per day: two converted days of 1.x (UTC
// midnight), a day of converted hours and five days of version 2 from 2026-10-23 on, over
// the end of summer time in Berlin (2026-10-25).
var dayStart = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).Unix()

func dayData(seed int64) []*figures.Block {
	r := rand.New(rand.NewSource(seed))
	var out []*figures.Block
	for d := int64(0); d < 2; d++ {
		b := figures.NewBlock(dayStart+d*86400, 86400)
		b.Old, b.DirHist = true, nil
		for i := 0; i < 1300+r.Intn(100); i++ {
			b.Mask.Set(i)
		}
		b.Messages, b.PosADSB, b.PosMLAT = r.Int63n(1e7), r.Int63n(1e6), r.Int63n(1e5)
		b.Hist[r.Intn(60)] = b.PosADSB / 2
		b.RangeMaxM, b.RangeMaxTS = 250000+r.Float64()*1000, b.TS
		b.Vals[metrics.Aircraft].Take(float64(20 + r.Intn(40)))
		for i := 0; i < 200; i++ {
			b.Aircraft(uint32(0x400000 + r.Intn(400))).Grp = figures.Group(r.Intn(3))
		}
		out = append(out, b)
	}
	for h := int64(0); h < 24; h++ {
		b := figures.NewBlock(dayStart+2*86400+h*3600, figures.Hour)
		b.Old, b.DirHist = true, nil
		for i := 0; i < 40+r.Intn(20); i++ {
			b.Mask.Set(i)
		}
		b.Messages, b.PosADSB = r.Int63n(1e6), r.Int63n(1e5)
		b.Hist[r.Intn(60)] = b.PosADSB
		b.RangeMaxM, b.RangeMaxTS = r.Float64()*300000, b.TS
		b.Aircraft(uint32(0x400000 + r.Intn(400))).Grp = figures.ADSB
		out = append(out, b)
	}
	for h := int64(0); h < 5*24; h++ {
		ts := dayStart + 3*86400 + h*3600
		if h%29 == 7 { // a few hours without any row
			continue
		}
		b := figures.NewBlock(ts, figures.Hour)
		for m := int64(0); m < 60; m++ {
			if r.Intn(8) == 0 {
				continue
			}
			t := ts + m*60
			b.SetMinute(t)
			b.Messages += 1 + r.Int63n(900)
			b.Vals[metrics.Aircraft].Take(float64(10 + r.Intn(50)))
			b.Vals[metrics.Signal].Take(-float64(r.Intn(30)))
			for k := 0; k < r.Intn(6); k++ {
				if r.Intn(5) == 0 {
					b.PosMLAT++
					continue
				}
				b.PosADSB++
				if r.Intn(10) > 0 {
					b.Range(r.Float64()*400000, r.Intn(36), t+int64(r.Intn(60)))
				}
			}
		}
		b.SingleMsg, b.SinglePos = r.Int63n(5), r.Int63n(3)
		for i := 0; i < 30; i++ {
			first := ts + r.Int63n(3600)
			a := b.Aircraft(uint32(0x300000 + r.Intn(500)))
			a.Grp, a.Messages, a.First, a.Last = figures.Group(r.Intn(3)), 1+r.Int63n(100), first, first+r.Int63n(ts+3600-first)
		}
		out = append(out, b)
	}
	return out
}

// dataEnd is the end of dayData.
var dataEnd = dayStart + 8*86400

func openDays(t *testing.T, bs []*figures.Block) *store.DB {
	t.Helper()
	d, err := store.OpenMetrics(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.WriteBlocks(bs); err != nil {
		t.Fatal(err)
	}
	return d
}

// formAll forms days until nothing is left; it returns the number of steps.
func formAll(t *testing.T, d *store.DB, loc *time.Location, now int64) int {
	t.Helper()
	for n := 1; n < 1000; n++ {
		more, err := d.DayStep(loc, now, FormDay)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			return n
		}
	}
	t.Fatal("no end")
	return 0
}

// dayFigures turns a row of qd into the Figures of its day, the way a part of gather would be.
func dayFigures(r *store.DayRow, now int64) Figures {
	a := newAcc(r.TS, r.TS+r.Span)
	a.acRead = true
	a.whole(&r.Block, true)
	a.rows, a.firstNew, a.old = r.Rows, r.FirstNew, r.Old
	for i, e := range r.Ext {
		a.ext[i].min, a.ext[i].max, a.ext[i].n = e.Min, e.Max, e.N
	}
	return figuresOf(a, startedAt(0, now), nil)
}

// sameFigures compares two Figures; the measured values (sums kept as float32, SPEC 8) and
// the curves derived from them only to a relative 1e-6.
func sameFigures(a, b Figures) bool {
	for k := range a.Vals {
		x, y := a.Vals[k], b.Vals[k]
		if x.N != y.N || !near(x.Mean, y.Mean) || !near(x.Min, y.Min) || !near(x.Max, y.Max) {
			return false
		}
	}
	a.Vals, b.Vals = [metrics.NumKeys]Value{}, [metrics.NumKeys]Value{}
	return reflect.DeepEqual(a, b)
}

func near(x, y float64) bool { return math.Abs(x-y) <= 1e-6*math.Max(math.Abs(x), math.Abs(y)) }

// checkDays compares every row of qd with the day of the query over the rows of the hours.
func checkDays(t *testing.T, d *store.DB, loc *time.Location, now int64) {
	t.Helper()
	l := time.Unix(dayStart, 0).In(loc)
	from := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	q := &Q{Src: dbSource{d}, Now: func() time.Time { return utc(now) }}
	// All parts of the rows, also those Reception leaves out.
	g, err := q.gather(dayBounds(from, utc(dataEnd+2*86400), loc), now, store.NeedAll, false, false, loc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadDays(math.MinInt64, math.MaxInt64, store.NeedAll&^store.NeedDir|store.NeedDirRaw)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got.Rows {
		if r.DirHist, err = figures.DecodeDirHist(r.DirRaw); err != nil {
			t.Fatal(err)
		}
	}
	byDay := map[int64]*store.DayRow{}
	for _, r := range got.Rows {
		byDay[r.TS] = r
	}
	n := 0
	for _, p := range g.parts {
		w := figuresOf(p, startedAt(0, now), nil)
		r := byDay[w.From.Unix()]
		if w.Rows == 0 {
			if r != nil {
				t.Errorf("%s: row without figures", w.From.In(loc))
			}
			continue
		}
		n++
		if r == nil {
			t.Errorf("%s: no row", w.From.In(loc))
			continue
		}
		if r.Span != w.To.Unix()-w.From.Unix() {
			t.Errorf("%s: span %d", w.From.In(loc), r.Span)
		}
		if f := dayFigures(r, now); !sameFigures(f, w) {
			t.Errorf("%s:\n got %+v\nwant %+v", w.From.In(loc), f, w)
		}
	}
	if n != len(got.Rows) || n < 8 {
		t.Errorf("%d rows, want %d", len(got.Rows), n)
	}
	if got.Zone != loc.String() || got.Until(loc) != math.MaxInt64 {
		t.Errorf("state %q %v %d", got.Zone, got.Pending, got.Dirty)
	}
}

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// A row per day is the sum of its hours, also over a change of summer time and in a zone
// with half hours, where the hours at midnight are divided by their minutes. Converted
// days of 1.x go whole to the day in which they start.
func TestFormDays(t *testing.T) {
	now := dataEnd + 60*86400
	for _, name := range []string{"UTC", "Europe/Berlin", "Asia/Kolkata"} {
		t.Run(name, func(t *testing.T) {
			loc := zone(t, name)
			d := openDays(t, dayData(1))
			formAll(t, d, loc, now)
			checkDays(t, d, loc, now)
		})
	}
}

// midnightZones change to summer time at midnight on these days: they have no 00:00.
var midnightZones = map[string]time.Time{
	"America/Santiago": time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC),
	"America/Havana":   time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC),
	"Atlantic/Azores":  time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC),
}

// A day without 00:00 has its row and its columns like any other, and forming the days comes to an end.
func TestFormDaysWithoutMidnight(t *testing.T) {
	oldStart, oldEnd := dayStart, dataEnd
	defer func() { dayStart, dataEnd = oldStart, oldEnd }()
	for name, change := range midnightZones {
		t.Run(name, func(t *testing.T) {
			dayStart = change.AddDate(0, 0, -5).Unix()
			dataEnd = dayStart + 8*86400
			now, loc := dataEnd+60*86400, zone(t, name)
			d := openDays(t, dayData(1))
			formAll(t, d, loc, now)
			checkDays(t, d, loc, now)

			from, to := utc(dayStart+86400), utc(dataEnd)
			for what, b := range map[string][]int64{"days": dayBounds(from, to, loc), "steps": stepBounds(from, to, StepDay, loc)} {
				dates := map[string]bool{}
				for i, x := range b[:len(b)-1] {
					l := time.Unix(x, 0).In(loc)
					dates[l.Format("2006-01-02")] = true
					if i > 0 && l.Add(-time.Second).Day() == l.Day() {
						t.Errorf("%s: %v is not the start of a day", what, l)
					}
				}
				if len(dates) != len(b)-1 || !dates[change.Format("2006-01-02")] {
					t.Errorf("%s: %d parts for the days %v", what, len(b)-1, dates)
				}
			}
		})
	}
}

// Another zone forms all days anew; nothing of the old zone stays.
func TestFormDaysZoneChange(t *testing.T) {
	now := dataEnd + 60*86400
	d := openDays(t, dayData(2))
	formAll(t, d, zone(t, "Europe/Berlin"), now)
	kolkata := zone(t, "Asia/Kolkata")
	if r, _ := d.ReadDays(math.MinInt64, math.MaxInt64, 0); r.Until(kolkata) != math.MinInt64 {
		t.Errorf("rows of Berlin count for Kolkata")
	}
	formAll(t, d, kolkata, now)
	checkDays(t, d, kolkata, now)
}

// A step that fails leaves the days before it and goes on from there.
func TestFormDaysResume(t *testing.T) {
	now := dataEnd + 60*86400
	loc := zone(t, "Europe/Berlin")
	d := openDays(t, dayData(3))
	stop := time.Date(2026, 10, 24, 0, 0, 0, 0, loc).Unix()
	failing := func(read func(from, to, res int64, ac bool) ([]*figures.Block, error), from, to int64) (*store.DayRow, error) {
		if from == stop {
			return nil, errors.New("interrupted")
		}
		return FormDay(read, from, to)
	}
	var err error
	for more := true; more && err == nil; {
		more, err = d.DayStep(loc, now, failing)
	}
	if err == nil {
		t.Fatal("no error")
	}
	r, err := d.ReadDays(math.MinInt64, math.MaxInt64, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Pending || r.Dirty != stop || r.Until(loc) != stop || len(r.Rows) != 4 || r.Rows[3].TS >= stop {
		t.Fatalf("after the failure: %+v", r)
	}
	formAll(t, d, loc, now)
	checkDays(t, d, loc, now)
}

// Writing an hour again forms its day again; the running day waits for its end.
func TestFormDaysAfterWrite(t *testing.T) {
	loc := zone(t, "Europe/Berlin")
	bs := dayData(4)
	d := openDays(t, bs)
	last := time.Date(2026, 10, 27, 0, 0, 0, 0, loc).Unix() // the last day of the data
	running := last + 5*3600
	formAll(t, d, loc, running)
	r, err := d.ReadDays(last, last+86400, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 0 || r.Dirty != last || r.Until(loc) != last {
		t.Errorf("running day: %d rows, dirty %d", len(r.Rows), r.Dirty)
	}

	now := dataEnd + 60*86400
	formAll(t, d, loc, now)
	day := time.Date(2026, 10, 25, 0, 0, 0, 0, loc).Unix()
	var h *figures.Block
	for _, b := range bs {
		if b.TS == day+5*3600 {
			h = b
		}
	}
	h.Messages += 1000
	if err := d.WriteBlocks([]*figures.Block{h}); err != nil {
		t.Fatal(err)
	}
	r, _ = d.ReadDays(day, day+1, 0)
	if r.Until(loc) != day || len(r.Rows) != 1 {
		t.Fatalf("after the write: until %d, want %d", r.Until(loc), day)
	}
	before := r.Rows[0].Messages
	formAll(t, d, loc, now)
	r, _ = d.ReadDays(day, day+1, 0)
	if r.Rows[0].Messages != before+1000 {
		t.Errorf("messages %d, want %d", r.Rows[0].Messages, before+1000)
	}
	checkDays(t, d, loc, now)
}

// The writer forms the days in the background after a write; hours waiting for the next
// write make their days out of date.
func TestWriterFormsDays(t *testing.T) {
	loc := zone(t, "Asia/Kolkata")
	now := utc(dataEnd + 60*86400)
	dir := t.TempDir()
	w := store.NewWriter(func() string { return filepath.Join(dir, "adsbwatch.db") })
	w.Now = func() time.Time { return now }
	w.Loc = func() *time.Location { return loc }
	w.FormDay = FormDay
	bs := dayData(5)
	w.AddBlocks(bs)
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	var r store.DayRows
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var err error
		if r, _, err = w.ReadDays(math.MinInt64, math.MaxInt64, 0); err != nil {
			t.Fatal(err)
		}
		if r.Until(loc) == math.MaxInt64 {
			break
		}
	}
	if r.Until(loc) != math.MaxInt64 || len(r.Rows) < 8 {
		t.Fatalf("not formed: %d rows, %+v", len(r.Rows), r)
	}
	ac, ok, err := w.DayAircraft(math.MinInt64, math.MaxInt64)
	if err != nil || !ok || len(ac) == 0 {
		t.Errorf("aircraft: %d, %v, %v", len(ac), ok, err)
	}
	h := bs[len(bs)-1]
	w.AddBlocks([]*figures.Block{h})
	if r, _, _ = w.ReadDays(0, 1, 0); !r.Pending || r.Dirty != h.TS {
		t.Errorf("waiting hour: %+v", r)
	}
	if err := w.Close(now); err != nil {
		t.Fatal(err)
	}
}

// daySource is a dbSource that also gives the rows per day; blocks counts the hours it read.
type daySource struct {
	dbSource
	blocks *int
}

func (s daySource) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	bs, ok, err := s.dbSource.ReadNeeded(from, to, res, need)
	if res == figures.Hour {
		*s.blocks += len(bs)
	}
	return bs, ok, err
}

func (s daySource) ReadDays(from, to int64, need store.Need) (store.DayRows, bool, error) {
	r, err := s.d.ReadDays(from, to, need)
	return r, true, err
}

func (s daySource) DayAircraft(from, to int64) ([]store.DayAc, bool, error) {
	a, err := s.d.DayAircraft(from, to)
	return a, true, err
}

func sameAll(t *testing.T, what string, a, b []Figures) {
	t.Helper()
	if len(a) != len(b) {
		t.Errorf("%s: %d points with rows per day, %d without", what, len(a), len(b))
		return
	}
	for i := range a {
		if !sameFigures(a[i], b[i]) {
			t.Errorf("%s, point %d (%s): different in %s", what, i, a[i].From, fieldsDiffer(a[i], b[i]))
		}
	}
}

// Every query gives the same with and without the rows per day, in zones with whole and with
// half hours, for ranges that start and end inside a day, and where the rows of qd are
// current for only a part of the time or the minute rows still exist (Kolkata).
func TestQueriesSameWithDayRows(t *testing.T) {
	nows := []int64{dataEnd + 60*86400, dayStart + 4*86400 + 31*86400 + 3*3600, dataEnd + 3*86400}
	for _, name := range []string{"UTC", "Europe/Berlin", "Asia/Kolkata"} {
		for k, now := range nows {
			loc := zone(t, name)
			d := openDays(t, dayData(int64(10+k)))
			formAll(t, d, loc, now)
			var withBlocks, withoutBlocks int
			with := &Q{Src: daySource{dbSource{d}, &withBlocks}, Now: func() time.Time { return utc(now) }}
			without := &Q{Src: noDays{dbSource{d}, &withoutBlocks}, Now: func() time.Time { return utc(now) }}
			ranges := []Range{
				{From: utc(dayStart - 2*86400), To: utc(dataEnd + 2*86400), Loc: loc},
				{From: utc(dayStart + 86400 + 5*3600 + 1800), To: utc(dayStart + 6*86400 + 9*3600 + 600), Loc: loc},
				{From: utc(dayStart + 2*86400), To: utc(dayStart + 5*86400), Loc: loc},
				{From: utc(dayStart + 3*86400 + 4*3600), To: utc(dayStart + 3*86400 + 20*3600), Loc: loc},
			}
			for i, r := range ranges {
				what := name + " " + strconv.Itoa(k) + " range " + strconv.Itoa(i)
				a, err := with.Reception(r)
				if err != nil {
					t.Fatal(err)
				}
				b, err := without.Reception(r)
				if err != nil {
					t.Fatal(err)
				}
				if a.Head != b.Head || a.AvgDays != b.AvgDays || !near(a.Avg.Messages, b.Avg.Messages) ||
					!near(a.Avg.Aircraft, b.Avg.Aircraft) || !near(a.Avg.PosADSB, b.Avg.PosADSB) || !near(a.Avg.PosMLAT, b.Avg.PosMLAT) {
					t.Errorf("%s: reception\n %+v\n %+v", what, a, b)
				}
				sameAll(t, what+" reception total", []Figures{a.Total}, []Figures{b.Total})
				sameAll(t, what+" reception days", a.Days, b.Days)
				for _, step := range []Step{StepDay, StepWeek, Step(time.Hour), Step(48 * time.Hour)} {
					for _, ac := range []bool{false, true} {
						sa, err := with.Series(r, step, Want{Aircraft: ac})
						if err != nil {
							t.Fatal(err)
						}
						sb, err := without.Series(r, step, Want{Aircraft: ac})
						if err != nil {
							t.Fatal(err)
						}
						if sa.Head != sb.Head {
							t.Errorf("%s step %d: head %+v, want %+v", what, step, sa.Head, sb.Head)
						}
						sameAll(t, what+" step "+strconv.Itoa(int(step)), sa.Points, sb.Points)
					}
				}
				da, err := with.Directions(r)
				if err != nil {
					t.Fatal(err)
				}
				db, err := without.Directions(r)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(da, db) {
					t.Errorf("%s: directions\n %+v\n %+v", what, da, db)
				}
				ta, err := with.Stats(r)
				if err != nil {
					t.Fatal(err)
				}
				tb, err := without.Stats(r)
				if err != nil {
					t.Fatal(err)
				}
				if ta.Head != tb.Head {
					t.Errorf("%s: stats head %+v, want %+v", what, ta.Head, tb.Head)
				}
			}
			if k == 0 {
				// With the rows per day far fewer hours are read for the whole range.
				var n1, n2 int
				with.Src = daySource{dbSource{d}, &n1}
				without.Src = noDays{dbSource{d}, &n2}
				if _, err := with.Reception(ranges[0]); err != nil {
					t.Fatal(err)
				}
				if _, err := without.Reception(ranges[0]); err != nil {
					t.Fatal(err)
				}
				if n1 >= n2/4 {
					t.Errorf("%s: %d hours read with the rows per day, %d without", name, n1, n2)
				}
			}
		}
	}
}

// A query for one key, which reads only the parts of the rows the key needs, gives the same
// values as one that reads them all: from days, hours and minutes, with rows of 1.x.
func TestSeriesOfOneKey(t *testing.T) {
	bs := dayData(3)
	for _, b := range append([]*figures.Block(nil), bs...) {
		if b.Span != figures.Hour || b.TS < dayStart+2*86400 {
			continue
		}
		for m := int64(0); m < 60; m += 7 { // some minute rows, converted ones for converted hours
			c := figures.NewBlock(b.TS+m*60, figures.Minute)
			c.Old, c.Messages, c.PosADSB, c.PosMLAT = b.Old, 100+m, 5+m, m
			c.SetMinute(c.TS)
			c.Range(float64(50000+m*3000), -1, c.TS)
			c.Vals[metrics.Aircraft].Take(float64(20 + m))
			c.Vals[metrics.Signal].Take(float64(-m))
			bs = append(bs, c)
		}
	}
	loc, now := zone(t, "Europe/Berlin"), dataEnd+3600
	d := openDays(t, bs)
	formAll(t, d, loc, now)
	var n int
	q := &Q{Src: daySource{dbSource{d}, &n}, Now: func() time.Time { return utc(now) }}
	valued := map[metrics.Key]bool{}
	for _, from := range []int64{dayStart - 86400, dayStart + 2*86400 + 1800, dayStart + 4*86400 + 777} {
		r := Range{From: utc(from), To: utc(now), Loc: loc}
		for _, step := range []Step{StepDay, StepWeek, Step(time.Hour), Step(15 * time.Minute)} {
			all, err := q.Series(r, step, Want{})
			if err != nil {
				t.Fatal(err)
			}
			for k := metrics.Key(0); int(k) < metrics.NumKeys; k++ {
				one, err := q.Series(r, step, Want{Keys: []metrics.Key{k}})
				if err != nil {
					t.Fatal(err)
				}
				if one.Head != all.Head || len(one.Points) != len(all.Points) {
					t.Fatalf("%s step %d: %+v, want %+v", k, step, one.Head, all.Head)
				}
				for i, p := range one.Points {
					if p.Vals[k] != all.Points[i].Vals[k] {
						t.Fatalf("%s step %d at %s: %+v, want %+v", k, step, p.From, p.Vals[k], all.Points[i].Vals[k])
					}
					valued[k] = valued[k] || p.Vals[k].N > 0
				}
			}
		}
	}
	for _, k := range append([]metrics.Key{metrics.Aircraft, metrics.Signal}, derivedKeys[:]...) {
		if !valued[k] {
			t.Errorf("%s: no value at all", k)
		}
	}
}

// noDays hides the rows per day of a daySource.
type noDays struct {
	dbSource
	blocks *int
}

func (s noDays) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	return daySource{s.dbSource, s.blocks}.ReadNeeded(from, to, res, need)
}

// fieldsDiffer names the fields of two Figures that differ, with their values.
func fieldsDiffer(a, b Figures) string {
	var out string
	x, y := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := 0; i < x.NumField(); i++ {
		if f := x.Type().Field(i).Name; f == "Vals" {
			for k := range a.Vals {
				if u, v := a.Vals[k], b.Vals[k]; u.N != v.N || !near(u.Mean, v.Mean) || !near(u.Min, v.Min) || !near(u.Max, v.Max) {
					out += " Vals[" + metrics.Key(k).String() + "] " + fmt.Sprintf("%+v/%+v", u, v)
				}
			}
		} else if !reflect.DeepEqual(x.Field(i).Interface(), y.Field(i).Interface()) {
			out += " " + f + " " + fmt.Sprintf("%+v/%+v", x.Field(i).Interface(), y.Field(i).Interface())
		}
	}
	return out
}
