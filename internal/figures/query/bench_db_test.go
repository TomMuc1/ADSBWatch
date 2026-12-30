package query

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// peakHeap runs f and returns its duration and the largest heap in use above the heap
// before it, sampled every 10 ms.
func peakHeap(f func() error) (time.Duration, uint64, error) {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse
	var peak uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(10 * time.Millisecond)
		defer t.Stop()
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				runtime.ReadMemStats(&m)
				if m.HeapInuse > atomic.LoadUint64(&peak) {
					atomic.StoreUint64(&peak, m.HeapInuse)
				}
			}
		}
	}()
	start := time.Now()
	err := f()
	d := time.Since(start)
	close(stop)
	<-done
	runtime.ReadMemStats(&ms)
	p := atomic.LoadUint64(&peak)
	if ms.HeapInuse > p {
		p = ms.HeapInuse
	}
	if p < base {
		return d, 0, err
	}
	return d, p - base, err
}

// TestQueryBench measures the queries of the pages (series with all keys, the 7-day line
// of extras.go:119) on a large metrics.db, by the path of the pages: whole days come from the
// rows of qd (days.go), which the file needs (tools/seedv2/seed.go forms them). Every case
// asks a Q of its own, so nothing comes from the cache (cold; on a Pi one process per case
// after dropping the page cache).
// Opt-in: ADSB_QUERYBENCH_DB=<metrics.db>; ADSB_QUERYBENCH_END=YYYY-MM-DDTHH:MM (UTC) is
// "now" of the queries, default the newest hour in the file plus one hour;
// ADSB_QUERYBENCH_ZONE the time zone of the ranges, default Europe/Berlin. Read only.
func TestQueryBench(t *testing.T) {
	path := os.Getenv("ADSB_QUERYBENCH_DB")
	if path == "" {
		t.Skip("set ADSB_QUERYBENCH_DB")
	}
	d, err := store.OpenMetrics(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var now time.Time
	if e := os.Getenv("ADSB_QUERYBENCH_END"); e != "" {
		if now, err = time.Parse("2006-01-02T15:04", e); err != nil {
			t.Fatal(err)
		}
	} else {
		var last int64
		if err := d.SQL.QueryRow(`SELECT MAX(ts) FROM q60`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		now = time.Unix(last+figures.Hour, 0).UTC()
	}
	zone := os.Getenv("ADSB_QUERYBENCH_ZONE")
	if zone == "" {
		zone = "Europe/Berlin"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	var hours int // rows of q60 read by the current case
	var q *Q
	newQ := func() {
		hours = 0
		q = &Q{Src: daySource{dbSource{d}, &hours}, Now: func() time.Time { return now }}
	}
	var qdRows int
	d.SQL.QueryRow(`SELECT count(*) FROM qd`).Scan(&qdRows)
	cs, err := d.CountStart()
	if err != nil {
		t.Fatal(err)
	}
	from := time.Unix(cs, 0)
	year := Range{From: from, To: now, Loc: loc}
	month := Range{From: now.AddDate(0, 0, -30), To: now, Loc: loc}
	day := Range{From: now.Add(-24 * time.Hour), To: now, Loc: loc}
	cases := []struct {
		name string
		f    func() (string, error)
	}{
		{"reception max", func() (string, error) {
			r, err := q.Reception(year)
			return fmt.Sprintf("%d days, %d aircraft", len(r.Days), r.Total.Aircraft.Total), err
		}},
		{"reception 30d", func() (string, error) {
			r, err := q.Reception(month)
			return fmt.Sprintf("%d days, %d aircraft", len(r.Days), r.Total.Aircraft.Total), err
		}},
		{"directions max", func() (string, error) {
			_, err := q.Directions(year)
			return "", err
		}},
		{"series max days", func() (string, error) {
			s, err := q.Series(year, StepDay, Want{})
			return fmt.Sprintf("%d points", len(s.Points)), err
		}},
		{"series 24h 2min", func() (string, error) {
			s, err := q.Series(day, Step(2*time.Minute), Want{})
			return fmt.Sprintf("%d points", len(s.Points)), err
		}},
		{"7-day line 24h", func() (string, error) {
			v, err := q.Reference(day, Step(2*time.Minute), metrics.Aircraft)
			return fmt.Sprintf("%d points", len(v)), err
		}},
	}
	st, _ := os.Stat(path)
	fmt.Printf("query bench %s (%.0f MB, %d days in qd), zone %s, now %s, counting from %s, %s/%s\n", path,
		float64(st.Size())/1e6, qdRows, zone, now.Format(time.RFC3339), from.UTC().Format("2006-01-02"),
		runtime.GOOS, runtime.GOARCH)
	fmt.Printf("%-32s %10s %12s %10s  %s\n", "query", "seconds", "peak heap MB", "hours read", "result")
	// One subtest per query, so that each can run in a process of its own
	// (-test.run 'TestQueryBench/reception_max'): on a small Pi one may run out of memory.
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var res string
			newQ()
			dur, peak, err := peakHeap(func() error {
				var err error
				res, err = c.f()
				return err
			})
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			fmt.Printf("%-32s %10.2f %12.1f %10d  %s\n", c.name, dur.Seconds(), float64(peak)/1e6, hours, res)
		})
	}
}
