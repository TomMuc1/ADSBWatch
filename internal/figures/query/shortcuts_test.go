package query

import (
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// quickSource is a dbSource with the shortcuts of store.Writer; used counts the answers they gave.
type quickSource struct {
	dbSource
	used *int
}

func (s quickSource) MinuteSums(from, to int64, k metrics.Key) ([]store.MinuteSum, bool, error) {
	m, ok, err := s.d.MinuteSums(from, to, k)
	if ok {
		*s.used += len(m)
	}
	return m, ok, err
}

func (s quickSource) ReadHourExtremes(from, to int64) (map[int64]store.HourExtremes, error) {
	m, err := s.d.ReadHourExtremes(from, to)
	*s.used += len(m)
	return m, err
}

// minuteData is ten days of hours with their minutes: minutes and hours without messages or
// without a row, an hour whose minutes are missing and minutes whose hour is.
func minuteData(seed int64, start int64) []*figures.Block {
	r := rand.New(rand.NewSource(seed))
	var out []*figures.Block
	for ts := start; ts < start+10*86400; ts += figures.Hour {
		h := figures.NewBlock(ts, figures.Hour)
		kind := r.Intn(30)
		for m := int64(0); m < 60; m++ {
			if r.Intn(9) == 0 {
				continue
			}
			t := ts + m*60
			b := figures.NewBlock(t, figures.Minute)
			if r.Intn(9) > 0 {
				n := 1 + r.Int63n(9000)
				b.SetMinute(t)
				h.SetMinute(t)
				b.Messages, b.PosADSB, b.PosMLAT = n, r.Int63n(300), r.Int63n(20)
			}
			b.Vals[metrics.Aircraft].Take(float64(r.Intn(50)))
			b.Vals[metrics.Signal].Take(-r.Float64() * 30)
			for k := 0; k < r.Intn(5); k++ {
				b.Range(r.Float64()*400000, r.Intn(36), t+int64(r.Intn(60)))
			}
			h.Messages, h.PosADSB, h.PosMLAT = h.Messages+b.Messages, h.PosADSB+b.PosADSB, h.PosMLAT+b.PosMLAT
			for i := range h.Vals {
				h.Vals[i].Add(b.Vals[i])
			}
			for k, n := range b.Hist {
				h.Hist[k] += n
			}
			if b.RangeMaxM > h.RangeMaxM || h.RangeMaxM != h.RangeMaxM {
				h.RangeMaxM, h.RangeMaxTS = b.RangeMaxM, b.RangeMaxTS
			}
			if kind != 1 {
				out = append(out, b)
			}
		}
		if kind != 2 {
			out = append(out, h)
		}
	}
	return out
}

// The 7-day line from one sum of the minutes and the curves with the extremes kept per hour are
// what the full minute rows give.
func TestShortcutsGiveTheSame(t *testing.T) {
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).Unix() // the clocks change on 25 October
	for seed := int64(1); seed <= 3; seed++ {
		d := openDays(t, minuteData(seed, start))
		end := start + 10*86400
		for more := true; more; {
			var err error
			if more, err = d.HourStep(end+7200, FormHour); err != nil {
				t.Fatal(err)
			}
		}
		used := 0
		for _, name := range []string{"Europe/Berlin", "Asia/Kolkata"} {
			loc := zone(t, name)
			for _, back := range []int64{0, 3725, 40 * 3600} {
				now := utc(end - back)
				slow := &Q{Src: dbSource{d}, Now: func() time.Time { return now }}
				quick := &Q{Src: quickSource{dbSource{d}, &used}, Now: slow.Now}
				same := func(what string, ask func(q *Q) (any, error)) {
					t.Helper()
					want, err1 := ask(slow)
					was := used
					got, err2 := ask(quick)
					if err1 != nil || err2 != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("%d %s %d %s: differs (%v, %v)", seed, name, back, what, err1, err2)
					}
					if used == was {
						t.Errorf("%s: no shortcut taken", what)
					}
				}
				for _, k := range []metrics.Key{metrics.Msgs, metrics.PosADSB, metrics.PosMLAT} {
					for _, c := range []struct{ span, step time.Duration }{{24 * time.Hour, 2 * time.Minute}, {time.Hour, time.Minute}, {6 * time.Hour, 15 * time.Minute}} {
						same("7-day line of "+k.String(), func(q *Q) (any, error) {
							return q.Reference(Range{From: now.Add(-c.span), To: now, Loc: loc}, Step(c.step), k)
						})
					}
				}
				for _, keys := range [][]metrics.Key{nil, {metrics.Msgs}, {metrics.RangeMed, metrics.Signal}} {
					for _, step := range []time.Duration{time.Hour, 3 * time.Hour} {
						same("curves", func(q *Q) (any, error) {
							return q.Series(Range{From: now.Add(-8*24*time.Hour - 7*time.Minute), To: now, Loc: loc}, Step(step), Want{Keys: keys})
						})
					}
				}
			}
		}
	}
}

// Writing a minute or its hour again drops the extremes of the hour; the job forms them anew, but
// only for hours that have ended.
func TestHourExtremesFollowWrites(t *testing.T) {
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).Unix()
	d := openDays(t, minuteData(4, start))
	form := func(now int64) map[int64]store.HourExtremes {
		t.Helper()
		for more := true; more; {
			var err error
			if more, err = d.HourStep(now, FormHour); err != nil {
				t.Fatal(err)
			}
		}
		m, err := d.ReadHourExtremes(0, 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	hour := start + 5*86400 + 7*3600
	if m := form(hour + 1800); len(m) < 100 || m[hour] != (store.HourExtremes{}) {
		t.Fatalf("%d hours, the running one: %+v", len(m), m[hour])
	}
	b := figures.NewBlock(hour+300, figures.Minute)
	b.SetMinute(b.TS)
	b.Messages = 60 * 1000000
	before := form(hour + 7200)[hour]
	if err := d.WriteBlocks([]*figures.Block{b}); err != nil {
		t.Fatal(err)
	}
	if m, _ := d.ReadHourExtremes(hour, hour+1); len(m) != 0 {
		t.Fatal("extremes still there after a write")
	}
	if after := form(hour + 7200)[hour]; before[0].N == 0 || after[0].Max != 1000000 || after[0].Max == before[0].Max {
		t.Errorf("before %+v, after %+v", before[0], after[0])
	}
}

// The writer forms the extremes in the background, and rows still waiting take them back.
func TestWriterFormsHours(t *testing.T) {
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).Unix()
	now := utc(start + 5*86400)
	path := filepath.Join(t.TempDir(), "adsbwatch.db")
	w := store.NewWriter(func() string { return path })
	w.Now = func() time.Time { return now }
	w.FormDay, w.FormHour = FormDay, FormHour
	bs := minuteData(6, start)[:1500]
	w.AddBlocks(bs)
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	var m map[int64]store.HourExtremes
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && len(m) < 20; time.Sleep(20 * time.Millisecond) {
		var err error
		if m, err = w.ReadHourExtremes(start, start+86400); err != nil {
			t.Fatal(err)
		}
	}
	if len(m) < 20 {
		t.Fatalf("%d hours formed", len(m))
	}
	w.AddBlocks(bs[:1])
	if m, _ := w.ReadHourExtremes(start, start+86400); m[figures.Start(bs[0].TS, figures.Hour)] != (store.HourExtremes{}) {
		t.Error("extremes of an hour with a waiting minute")
	}
	if _, ok, _ := w.MinuteSums(start, start+3600, metrics.Msgs); ok {
		t.Error("sums without the waiting minute")
	}
	if err := w.Close(now); err != nil {
		t.Fatal(err)
	}
}
