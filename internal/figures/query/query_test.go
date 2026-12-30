package query

import (
	"math"
	"math/rand"
	"sort"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// base is a Monday, 00:00 UTC (2026-11-02).
var base = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()

// fake is a Source over blocks in memory; minute rows before keep are gone (nightly deletion).
type fake struct {
	hours, mins []*figures.Block
	cs, keep    int64
}

func (f *fake) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	src := f.hours
	if res == figures.Minute {
		src = f.mins
	}
	var out []*figures.Block
	for _, b := range src {
		if b.TS < from || b.TS >= to || (res == figures.Minute && b.TS < f.keep) {
			continue
		}
		c := b.Clone()
		// Like the store, leave out what is not asked for: a query reading too little shows.
		if need&store.NeedAc == 0 {
			c.Ac = nil
		}
		if need&store.NeedHist == 0 {
			c.Hist = map[int]int64{}
		}
		if need&store.NeedDir == 0 {
			c.DirHist, c.SingleMsg, c.SinglePos = nil, 0, 0
		}
		if need&store.NeedVals == 0 {
			c.Vals = [metrics.NumKeys]figures.Val{}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, true, nil
}

func (f *fake) CountStart() (int64, error) { return f.cs, nil }

// world is an invented reception: messages per minute, positions and aircraft, from which
// the rows are built and against which the answers are counted independently.
type world struct {
	msgs   map[int64]int64 // by minute
	pos    []posEv
	planes []plane
}

type posEv struct {
	t      int64
	dist   float64
	sector int
	mlat   bool
}

type plane struct {
	hex         uint32
	first, last int64
	grp         figures.Group
}

func invent(hours int, seed int64) *world {
	r := rand.New(rand.NewSource(seed))
	w := &world{msgs: map[int64]int64{}}
	end := base + int64(hours)*3600
	for m := base; m < end; m += 60 {
		if r.Intn(10) > 0 { // some minutes without messages
			w.msgs[m] = int64(1 + r.Intn(900))
		}
	}
	for t := base; t < end; t += int64(1 + r.Intn(40)) {
		w.pos = append(w.pos, posEv{t: t, dist: r.Float64() * 450000, sector: r.Intn(36), mlat: r.Intn(5) == 0})
	}
	for i := 0; i < hours*6; i++ {
		first := base + r.Int63n(end-base)
		last := first + r.Int63n(3*3600)
		if last >= end {
			last = end - 1
		}
		w.planes = append(w.planes, plane{hex: uint32(0x300000 + i), first: first, last: last,
			grp: figures.Group(r.Intn(3))})
	}
	return w
}

// rows builds the q60 and q1 rows of the world the way the counter would.
func (w *world) rows() (hours, mins []*figures.Block) {
	hb := map[int64]*figures.Block{}
	mb := map[int64]*figures.Block{}
	get := func(m map[int64]*figures.Block, ts, span int64) *figures.Block {
		ts = figures.Start(ts, span)
		if m[ts] == nil {
			m[ts] = figures.NewBlock(ts, span)
			if span == figures.Minute {
				m[ts].DirHist, m[ts].Ac = nil, nil
			}
		}
		return m[ts]
	}
	for m, n := range w.msgs {
		for _, b := range []*figures.Block{get(hb, m, figures.Hour), get(mb, m, figures.Minute)} {
			b.Messages += n
			b.SetMinute(m)
			b.Vals[metrics.Signal].Take(float64(-n % 30))
		}
		get(hb, m, figures.Hour).SingleMsg += n % 3
	}
	for _, p := range w.pos {
		for _, b := range []*figures.Block{get(hb, p.t, figures.Hour), get(mb, p.t, figures.Minute)} {
			if p.mlat {
				b.PosMLAT++
				continue
			}
			b.PosADSB++
			b.Range(p.dist, p.sector, p.t)
		}
	}
	for _, p := range w.planes {
		for h := figures.Start(p.first, figures.Hour); h <= p.last; h += figures.Hour {
			a := get(hb, h, figures.Hour).Aircraft(p.hex)
			a.Grp = p.grp
			a.First, a.Last = max64(p.first, h), min64(p.last, h+figures.Hour-1)
			a.Messages = 1
		}
	}
	for _, b := range hb {
		hours = append(hours, b)
	}
	for _, b := range mb {
		mins = append(mins, b)
	}
	return hours, mins
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// truth counts [from, to) (minute bounds) directly from the world.
type truth struct {
	minutes, messages, posADSB, posMLAT int64
	bands                               [NumBands]int64
	rangeMax                            float64
	ac                                  [3]int
}

func (w *world) count(from, to int64) truth {
	var t truth
	for m, n := range w.msgs {
		if m >= from && m < to {
			t.minutes++
			t.messages += n
		}
	}
	for _, p := range w.pos {
		if m := figures.Start(p.t, 60); m < from || m >= to {
			continue
		}
		if p.mlat {
			t.posMLAT++
			continue
		}
		t.posADSB++
		b := int(p.dist) / figures.BinM * figures.BinM / BandWidthM
		if b >= NumBands {
			b = NumBands - 1
		}
		t.bands[b]++
		t.rangeMax = math.Max(t.rangeMax, p.dist)
	}
	for _, p := range w.planes {
		if p.first < to && p.last >= from {
			t.ac[p.grp]++
		}
	}
	return t
}

func check(t *testing.T, what string, f Figures, want truth) {
	t.Helper()
	got := truth{minutes: f.Minutes, messages: f.Messages, posADSB: f.PosADSB, posMLAT: f.PosMLAT, bands: f.Bands,
		rangeMax: f.RangeMaxM, ac: [3]int{f.Aircraft.NoPos, f.Aircraft.MLAT, f.Aircraft.ADSB}}
	if got != want {
		t.Errorf("%s:\n got %+v\nwant %+v", what, got, want)
	}
}

func newQ(w *world, now int64) *Q {
	h, m := w.rows()
	return &Q{Src: &fake{hours: h, mins: m, cs: base, keep: now - int64(figures.KeepMinutes/time.Second)},
		Now: func() time.Time { return time.Unix(now, 0) }}
}

func utc(s int64) time.Time { return time.Unix(s, 0).UTC() }

// Within the last 31 days every figure of any span with minute bounds is exact.
func TestReceptionExactRecent(t *testing.T) {
	w := invent(50, 1)
	now := base + 50*3600
	q := newQ(w, now)
	for _, r := range [][2]int64{
		{base + 97*60, base + 30*3600 + 13*60}, // both ends inside hours
		{base, base + 50*3600},                 // whole hours
		{base + 3600 + 60, base + 3600 + 120},  // one minute
		{base + 49*3600 + 600, now + 3600},     // until now
	} {
		got, err := q.Reception(Range{From: utc(r[0]), To: utc(r[1])})
		if err != nil {
			t.Fatal(err)
		}
		check(t, "total", got.Total, w.count(r[0], min64(r[1], now)))
		for _, d := range got.Days {
			check(t, "day "+d.From.String(), d, w.count(d.From.Unix(), d.To.Unix()))
		}
		if !got.Total.Complete || got.Old || !got.PartialSince.IsZero() {
			t.Errorf("new rows only, but %+v", got.Head)
		}
	}
}

// Days of a zone with half hours: within 31 days still exact from the minute rows.
func TestDaysHalfHourRecent(t *testing.T) {
	w := invent(72, 2)
	now := base + 72*3600
	q := newQ(w, now)
	kol, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Skip("no zone data")
	}
	got, err := q.Reception(Range{From: utc(base), To: utc(now), Loc: kol})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Days) != 4 {
		t.Fatalf("%d days", len(got.Days))
	}
	var single, singleDays int64
	h, _ := w.rows()
	for _, b := range h {
		single += b.SingleMsg
	}
	for _, d := range got.Days {
		check(t, d.From.In(kol).String(), d, w.count(d.From.Unix(), d.To.Unix()))
	}
	g, err := q.gather(dayBounds(utc(base), utc(now), kol), now, store.NeedAll, false, false, kol)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range g.parts {
		singleDays += p.singleMsg
	}
	check(t, "total", got.Total, w.count(base, now))
	if singleDays != single {
		t.Errorf("single messages: days %d, hours %d", singleDays, single)
	}
	dirs, err := q.Directions(Range{From: utc(base), To: utc(now), Loc: kol})
	if err != nil {
		t.Fatal(err)
	}
	for s, m := range dirs.MaxM {
		if m == 0 || m > 460000 {
			t.Errorf("direction %d: %v", s, m)
		}
	}
	if got.Total.Expected != 72*60 || got.Total.Missing != 72*60-got.Total.Minutes {
		t.Errorf("expected %d missing %d", got.Total.Expected, got.Total.Missing)
	}
}

// Older than 31 days, without minute rows: minutes exact, sums divided so that the days add
// up to the hours, aircraft, largest distance and values to the day in which the hour starts.
func TestDaysHalfHourOld(t *testing.T) {
	w := invent(72, 3)
	now := base + 60*86400
	q := newQ(w, now)
	kol, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Skip("no zone data")
	}
	got, err := q.Reception(Range{From: utc(base), To: utc(base + 72*3600), Loc: kol})
	if err != nil {
		t.Fatal(err)
	}
	all := w.count(base, base+72*3600)
	var msgs, pos, band0 int64
	for _, d := range got.Days {
		want := w.count(d.From.Unix(), d.To.Unix())
		if d.Minutes != want.minutes {
			t.Errorf("%s: minutes %d, want %d", d.From, d.Minutes, want.minutes)
		}
		msgs += d.Messages
		pos += d.PosADSB
		band0 += d.Bands[0]
		// aircraft: those with a row in an hour that starts in the day
		var ac int
		for _, p := range w.planes {
			for h := figures.Start(p.first, figures.Hour); h <= p.last; h += figures.Hour {
				if h >= d.From.Unix() && h < d.To.Unix() {
					ac++
					break
				}
			}
		}
		if d.Aircraft.Total != ac {
			t.Errorf("%s: aircraft %d, want %d", d.From, d.Aircraft.Total, ac)
		}
	}
	if msgs != all.messages || pos != all.posADSB || band0 != all.bands[0] || got.Total.Messages != all.messages {
		t.Errorf("days add up to %d/%d/%d, want %d/%d/%d", msgs, pos, band0, all.messages, all.posADSB, all.bands[0])
	}
	if got.Total.Aircraft.Total != len(w.planes) || got.Total.RangeMaxM != all.rangeMax {
		t.Errorf("total aircraft %d range %v, want %d %v", got.Total.Aircraft.Total, got.Total.RangeMaxM, len(w.planes), all.rangeMax)
	}
	// A range starting in the middle of an hour leaves that hour's aircraft out.
	cut, _ := q.Reception(Range{From: utc(base + 1800), To: utc(base + 3600)})
	if cut.Total.Aircraft.Total != 0 || cut.Total.Minutes != w.count(base+1800, base+3600).minutes {
		t.Errorf("half hour: %+v", cut.Total)
	}
}

func TestSeriesMinutes(t *testing.T) {
	w := invent(26, 4)
	now := base + 26*3600 + 17*60
	q := newQ(w, now)
	from := base + 24*3600 + 7*60
	s, err := q.Series(Range{From: utc(from), To: utc(now)}, Step(2*time.Minute), Want{Keys: []metrics.Key{metrics.Signal, metrics.RangeMed}, Aircraft: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.Points[0].From.Unix() != from-60 || len(s.Points) != int((now-(from-60)+119)/120) {
		t.Fatalf("steps: first %v, %d", s.Points[0].From, len(s.Points))
	}
	var sum int64
	for _, p := range s.Points {
		check(t, p.From.String(), p, w.count(p.From.Unix(), p.To.Unix()))
		sum += p.Messages
		if p.Vals[metrics.Noise].N != 0 {
			t.Fatal("key not asked for")
		}
	}
	if want := w.count(from-60, now).messages; sum != want {
		t.Errorf("sum %d, want %d", sum, want)
	}
}

func TestSeriesDaysAndWeeks(t *testing.T) {
	w := invent(24*15, 5)
	now := base + 15*86400
	q := newQ(w, now)
	ber, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no zone data")
	}
	r := Range{From: utc(base + 86400), To: utc(now), Loc: ber}
	s, err := q.Series(r, StepDay, Want{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Points {
		if p.From.In(ber).Hour() != 0 && p.From != s.Points[0].From {
			t.Errorf("day starts at %v", p.From.In(ber))
		}
		check(t, p.From.String(), Figures{Minutes: p.Minutes, Messages: p.Messages, PosADSB: p.PosADSB, PosMLAT: p.PosMLAT,
			Bands: p.Bands, RangeMaxM: p.RangeMaxM}, func() truth { x := w.count(p.From.Unix(), p.To.Unix()); x.ac = [3]int{}; return x }())
	}
	wk, err := q.Series(r, StepWeek, Want{})
	if err != nil {
		t.Fatal(err)
	}
	if len(wk.Points) != 3 || wk.Points[0].From.In(ber).Weekday() != time.Monday {
		t.Errorf("weeks: %d, first %v", len(wk.Points), wk.Points[0].From.In(ber))
	}
}

// Converted rows count whole where they start; the figures they lack only without them.
func TestOldRows(t *testing.T) {
	w := invent(48, 6)
	now := base + 48*3600
	h, m := w.rows()
	day := figures.NewBlock(base-86400, 86400) // a converted day before
	day.Old = true
	day.Messages, day.PosADSB = 1000, 10
	day.Hist[0] = 10
	day.Mask.Set(5)
	day.Aircraft(0x123456).Grp = figures.ADSB
	day.DirHist = nil
	oldHour := figures.NewBlock(base-3600, 3600)
	oldHour.Old = true
	oldHour.Messages = 7
	oldHour.Vals[metrics.Signal].Take(-10)
	oldMin := figures.NewBlock(base-1800, 60) // old minute rows carry only values
	oldMin.Old = true
	oldMin.Vals[metrics.Signal].Take(-20)
	h = append(h, day, oldHour)
	m = append(m, oldMin)
	q := &Q{Src: &fake{hours: h, mins: m, cs: base - 86400}, Now: func() time.Time { return utc(now) }}

	got, err := q.Reception(Range{From: utc(base - 86400), To: utc(now)})
	if err != nil {
		t.Fatal(err)
	}
	all := w.count(base, now)
	if got.Total.Messages != all.messages+1007 || got.Total.Complete || !got.Old ||
		got.PartialSince.Unix() != base || got.Total.Aircraft.Total != len(w.planes)+1 {
		t.Errorf("with old rows: messages %d complete %v head %+v", got.Total.Messages, got.Total.Complete, got.Head)
	}
	if got.Days[1].Complete != true || got.Days[0].Complete {
		t.Error("days: the new day is complete, the old one is not")
	}
	// Starting inside the converted day leaves it out; in the old hour, values from q1.
	in, _ := q.Series(Range{From: utc(base - 1800), To: utc(base)}, Step(time.Minute), Want{})
	var vals int64
	for _, p := range in.Points {
		vals += p.Vals[metrics.Signal].N
		if p.Messages != 0 {
			t.Errorf("old hour split by its start: %+v", p)
		}
	}
	if vals != 1 {
		t.Errorf("values of the old minute rows: %d", vals)
	}
	if in.Partial {
		t.Error("counting began before the range, not partial")
	}
	if late, _ := q.Reception(Range{From: utc(base - 2*86400), To: utc(base)}); !late.Partial {
		t.Error("counting began after the start of the range: partial")
	}
}

func TestAllot(t *testing.T) {
	for _, c := range []struct {
		n    int64
		w    []int64
		want []int64
	}{
		{10, []int64{1, 1, 1}, []int64{4, 3, 3}},
		{100, []int64{1, 1, 1}, []int64{34, 33, 33}},
		{7, []int64{0, 30, 30}, []int64{0, 4, 3}},
		{5, []int64{0, 0}, []int64{0, 0}},
	} {
		got := allot(c.n, c.w)
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("allot(%d, %v) = %v, want %v", c.n, c.w, got, c.want)
				break
			}
		}
	}
	if p := percent([]int64{1, 1, 1}); p[0]+p[1]+p[2] != 100 {
		t.Errorf("percent %v", p)
	}
}
