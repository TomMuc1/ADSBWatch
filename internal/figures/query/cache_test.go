package query

import (
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// countSrc counts the reads of a fake; it can be slow, fail and be replaced (Generation).
type countSrc struct {
	*fake
	reads atomic.Int64
	delay time.Duration
	fail  atomic.Bool
	gen   atomic.Uint64
	// in is the number of reads running now, most the largest it was.
	in, most atomic.Int32
}

func (c *countSrc) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	c.reads.Add(1)
	defer c.in.Add(-1)
	for n, m := c.in.Add(1), c.most.Load(); n > m && !c.most.CompareAndSwap(m, n); m = c.most.Load() {
	}
	time.Sleep(c.delay)
	if c.fail.Load() {
		return nil, true, errors.New("read failed")
	}
	return c.fake.ReadNeeded(from, to, res, need)
}

func (c *countSrc) Generation() uint64 { return c.gen.Load() }

func utcNow(t *int64) func() time.Time { return func() time.Time { return utc(*t) } }

// A long range (from 30 days) is calculated once and kept for 10 minutes; a replacement of
// the figures, a failure and a short range keep nothing.
func TestLongQueryCache(t *testing.T) {
	h, m := invent(48, 1).rows()
	now := base + 45*86400
	src := &countSrc{fake: &fake{hours: h, mins: m, cs: base, keep: now - int64(figures.KeepMinutes/time.Second)}}
	q := &Q{Src: src, Now: utcNow(&now)}
	long := Range{From: utc(base), To: utc(now), Loc: time.UTC}
	reads := func() int64 { return src.reads.Load() }

	first, err := q.Reception(long)
	if err != nil {
		t.Fatal(err)
	}
	n := reads()
	if n == 0 {
		t.Fatal("nothing read")
	}
	// The same range a few seconds later (a sliding range ends at now) comes from memory.
	now += 7
	long.To = utc(now - 3)
	again, err := q.Reception(long)
	if err != nil || reads() != n || !reflect.DeepEqual(first.Days[:40], again.Days[:40]) {
		t.Errorf("not kept: %d reads, want %d (%v)", reads(), n, err)
	}
	// Another zone, another key, another query: not the same entry.
	if _, err := q.Reception(Range{From: long.From, To: long.To, Loc: zone(t, "Europe/Berlin")}); err != nil || reads() == n {
		t.Errorf("another zone from memory: %d reads (%v)", reads(), err)
	}
	n = reads()
	if _, err := q.Directions(long); err != nil || reads() == n {
		t.Errorf("directions from the entry of reception: %d reads (%v)", reads(), err)
	}
	n = reads()
	s1, err := q.Series(long, StepDay, Want{Keys: []metrics.Key{metrics.Msgs}})
	if err != nil {
		t.Fatal(err)
	}
	n = reads()
	for _, w := range []Want{{Keys: []metrics.Key{metrics.Msgs}}, {Keys: []metrics.Key{metrics.Signal}}, {}, {Aircraft: true}} {
		if _, err := q.Series(long, StepDay, w); err != nil {
			t.Fatal(err)
		}
		if w.Keys != nil && w.Keys[0] == metrics.Msgs && !w.Aircraft {
			if reads() != n {
				t.Errorf("series asked again: %d reads, want %d", reads(), n)
			}
		} else if reads() == n {
			t.Errorf("series %+v taken from another one", w)
		}
		n = reads()
	}
	if s2, _ := q.Series(long, StepDay, Want{Keys: []metrics.Key{metrics.Msgs}}); reads() != n || !reflect.DeepEqual(s1.Points[:3], s2.Points[:3]) {
		t.Errorf("series: %d reads, want %d", reads(), n)
	}

	// After 10 minutes it is calculated again.
	n = reads()
	now += 9 * 60
	long.To = utc(now)
	q.Reception(long)
	if reads() != n {
		t.Errorf("after 9 min: %d reads, want %d", reads(), n)
	}
	now += 90
	long.To = utc(now)
	q.Reception(long)
	if reads() == n {
		t.Errorf("after 10 min and a half: from memory")
	}

	// A replacement of the figures (Clear, restore) drops everything kept.
	n = reads()
	src.gen.Add(1)
	q.Reception(long)
	if reads() == n {
		t.Errorf("after a replacement: from memory")
	}
	n = reads()
	q.Reception(long)
	if reads() != n {
		t.Errorf("after a replacement: not kept again")
	}

	// A failure is not kept.
	src.gen.Add(1)
	src.fail.Store(true)
	if _, err := q.Reception(long); err == nil {
		t.Fatal("no error")
	}
	src.fail.Store(false)
	if r, err := q.Reception(long); err != nil || r.Days == nil {
		t.Errorf("after the failure: %v", err)
	}

	// A short range is always read.
	short := Range{From: utc(now - 3*86400), To: utc(now), Loc: time.UTC}
	q.Reception(short)
	n = reads()
	q.Reception(short)
	if reads() == n {
		t.Errorf("a short range from memory")
	}
}

// Requests for the same long range arriving together calculate it once; another long query
// waits for it.
func TestLongQueriesOneAtATime(t *testing.T) {
	h, m := invent(48, 2).rows()
	now := base + 45*86400
	src := &countSrc{fake: &fake{hours: h, mins: m, cs: base, keep: now}, delay: 40 * time.Millisecond}
	q := &Q{Src: src, Now: utcNow(&now)}
	long := Range{From: utc(base), To: utc(now), Loc: time.UTC}
	if _, err := (&Q{Src: src, Now: utcNow(&now)}).Reception(long); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Q{Src: src, Now: utcNow(&now)}).Directions(long); err != nil {
		t.Fatal(err)
	}
	want := src.reads.Load()
	src.reads.Store(0)
	src.most.Store(0)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i < 3 {
				_, err = q.Reception(long)
			} else {
				_, err = q.Directions(long) // another long query: it waits, then runs by itself
			}
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	// Three requests for the same range read it once, the fourth query once for itself.
	if got := src.reads.Load(); got != want {
		t.Errorf("%d reads, want %d (one reception and one directions)", got, want)
	}
	if src.most.Load() != 1 {
		t.Errorf("%d reads at once", src.most.Load())
	}
}

// The seven days of the reference line give what seven queries of one day give, with fewer reads.
func TestReferenceSameAsSingleQueries(t *testing.T) {
	w := invent(9*24, 7)
	h, m := w.rows()
	for i, b := range append(append([]*figures.Block{}, h...), m...) {
		b.Vals[metrics.Aircraft].Take(float64(3 + i%40)) // for the messages per aircraft
	}
	for _, tc := range []struct {
		name     string
		from, to int64 // within the day of now
		step     time.Duration
		key      metrics.Key
	}{
		{"24 h", -24*3600 - 777, 0, 15 * time.Minute, metrics.Msgs},
		{"24 h, minutes", -24 * 3600, -1000, 2 * time.Minute, metrics.Signal},
		{"6 h", -6 * 3600, 0, time.Hour, metrics.RangeMed},
		{"1 h", -3600 - 33, -5, time.Minute, metrics.PosADSB},
		{"6 h", -6 * 3600, 0, 2 * time.Minute, metrics.PosMLAT},
		{"6 h", -6 * 3600, 0, 2 * time.Minute, metrics.MsgsPerAc},
		{"6 h", -6 * 3600, 0, 2 * time.Minute, metrics.RangeMax},
		{"24 h", -24*3600 - 777, 0, 2 * time.Minute, metrics.RangeMed},
	} {
		now := base + 8*86400 + 13*3600 + 1234
		src := &countSrc{fake: &fake{hours: h, mins: m, cs: base, keep: now - int64(figures.KeepMinutes/time.Second)}}
		q := &Q{Src: src, Now: utcNow(&now)}
		r := Range{From: utc(now + tc.from), To: utc(now + tc.to), Loc: time.UTC}
		got, err := q.Reference(r, Step(tc.step), tc.key)
		if err != nil {
			t.Fatal(err)
		}
		readsOnce := src.reads.Load()
		src.reads.Store(0)
		want := referenceEach(t, q, r, Step(tc.step), tc.key)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.name, got, want)
		}
		if each := src.reads.Load(); readsOnce > each || tc.from <= -24*3600 && readsOnce > 4 {
			t.Errorf("%s: %d reads in one go, %d one day at a time", tc.name, readsOnce, each)
		}
		valued := 0
		for _, v := range got {
			if v.N > 0 {
				valued++
			}
		}
		if valued == 0 {
			t.Errorf("%s: no value at all", tc.name)
		}
	}
}

// referenceEach is Reference as one query per day that reads all parts of the rows.
func referenceEach(t *testing.T, q *Q, r Range, step Step, key metrics.Key) []Value {
	t.Helper()
	now := q.now()
	r, _ = r.clip(now)
	starts := stepBounds(r.From, r.To, step, r.loc())
	starts = starts[:len(starts)-1]
	out := make([]Value, len(starts))
	sums := make([]float64, len(starts))
	for d := int64(1); d <= RefDays; d++ {
		shift := time.Duration(d) * 24 * time.Hour
		s, err := q.Series(Range{From: r.From.Add(-shift), To: r.To.Add(-shift), Loc: r.Loc}, step, Want{})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range s.Points {
			for i, st := range starts {
				v := p.Vals[key]
				if st != p.From.Add(shift).Unix() || v.N == 0 {
					continue
				}
				o := &out[i]
				if o.N == 0 || v.Min < o.Min {
					o.Min = v.Min
				}
				if o.N == 0 || v.Max > o.Max {
					o.Max = v.Max
				}
				sums[i] += v.Mean
				o.N++
			}
		}
	}
	for i := range out {
		if out[i].N > 0 {
			out[i].Mean = sums[i] / float64(out[i].N)
		}
	}
	return out
}

// goneSrc has no metrics.db while gone is set.
type goneSrc struct {
	*fake
	gone bool
}

func (g *goneSrc) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	if g.gone {
		return nil, false, nil
	}
	return g.fake.ReadNeeded(from, to, res, need)
}

// What was calculated while metrics.db could not be read is not kept: when it is back, the figures are there at once.
func TestNothingKeptWithoutDatabase(t *testing.T) {
	h, m := invent(48, 1).rows()
	now := base + 45*86400
	src := &goneSrc{&fake{hours: h, mins: m, cs: base, keep: now - int64(figures.KeepMinutes/time.Second)}, true}
	q := &Q{Src: src, Now: utcNow(&now)}
	long := Range{From: utc(base), To: utc(now), Loc: time.UTC}
	for _, gone := range []bool{true, false} {
		src.gone = gone
		r, err := q.Reception(long)
		d, err2 := q.Directions(long)
		s, err3 := q.Series(long, StepDay, Want{Keys: []metrics.Key{metrics.Msgs}})
		if err != nil || err2 != nil || err3 != nil || r.DBOK == gone || d.DBOK == gone || s.DBOK == gone {
			t.Errorf("gone %v: %v %v %v, %v %v %v", gone, r.DBOK, d.DBOK, s.DBOK, err, err2, err3)
		}
	}
}
