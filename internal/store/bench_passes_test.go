package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestPassBench measures the overflight queries of the service with its own code (ListPasses,
// FindPass, PassTrack, ListAlarms, ExportPasses, Stats) on a large file
// (targets: everyday <= 3 s, big evaluations <= 30 s, cold, Pi 2).
// Each case runs cold and warm and prints rows, seconds, the highest Go heap and the highest memory
// of the process. For cold figures run one process per case (ADSB_PASSBENCH_ONLY) with the page cache
// dropped before it.
//
// Opt-in: ADSB_PASSBENCH_DB=<adsbwatch.db>; it is opened like the service does, so an older schema is
// migrated (the time is printed). ADSB_PASSBENCH_BACKFILL=1 only packs the tracks
// of 1.x (with the altitude steps) and times it; the service does it in the background.
// ADSB_PASSBENCH_DROP is a shell command run before every cold run (on a Pi: sudo sh -c 'sync; echo 3
// > /proc/sys/vm/drop_caches'), ADSB_PASSBENCH_NOW=YYYY-MM-DDTHH:MM (UTC) the end of the data
// (default now), ADSB_PASSBENCH_TIMEOUT the limit of one run in seconds (default 300; the statistics
// cannot be stopped, the test ends when they exceed it), ADSB_PASSBENCH_ONLY a part of the case names
// to run (every name starts with c<number> and a space), ADSB_PASSBENCH_RUNS the runs per case (2:
// cold, warm; default 2).
func TestPassBench(t *testing.T) {
	path := os.Getenv("ADSB_PASSBENCH_DB")
	if path == "" {
		t.Skip("set ADSB_PASSBENCH_DB")
	}
	now := time.Now()
	if e := os.Getenv("ADSB_PASSBENCH_NOW"); e != "" {
		var err error
		if now, err = time.Parse("2006-01-02T15:04", e); err != nil {
			t.Fatal(err)
		}
	}
	envInt := func(name string, def int) int {
		e := os.Getenv(name)
		if e == "" {
			return def
		}
		n, err := strconv.Atoi(e)
		if err != nil {
			t.Fatal(name, err)
		}
		return n
	}
	limit := time.Duration(envInt("ADSB_PASSBENCH_TIMEOUT", 300)) * time.Second
	runs := envInt("ADSB_PASSBENCH_RUNS", 2)
	drop := os.Getenv("ADSB_PASSBENCH_DROP")
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.UTC
	}
	began := time.Now()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fmt.Printf("open (with migration, if due): %.1f s\n", time.Since(began).Seconds())
	if os.Getenv("ADSB_PASSBENCH_BACKFILL") != "" {
		began := time.Now()
		n, err := d.PackTracks(func() (float64, float64, bool) { return 50, 8, true }, nil)
		fmt.Printf("packing the tracks of 1.x: %d tracks, %.1f s, err %v\n", n, time.Since(began).Seconds(), err)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var passes, alarms int
	var lo, hi int64
	if err := d.SQL.QueryRow(`SELECT MAX(id), MIN(first_ts), MAX(first_ts) FROM passes`).Scan(&passes, &lo, &hi); err != nil {
		t.Fatal(err)
	}
	if err := d.SQL.QueryRow(`SELECT MAX(id) FROM alarms`).Scan(&alarms); err != nil {
		t.Fatal(err)
	}
	if old, err := hasOldTracks(d); err != nil || old {
		t.Fatalf("the tracks are not packed yet: run once with ADSB_PASSBENCH_BACKFILL=1 (%v)", err)
	}
	st, _ := os.Stat(path)
	fmt.Printf("pass bench %s: about %d passes, %d alarms, %.0f MB, %s/%s\n", path, passes, alarms,
		float64(st.Size())/1e6, runtime.GOOS, runtime.GOARCH)

	mid := (lo + hi) / 2
	var midID int64
	if err := d.SQL.QueryRow(`SELECT id FROM passes WHERE first_ts >= ? ORDER BY first_ts, id LIMIT 1`, mid).Scan(&midID); err != nil {
		t.Fatal(err)
	}
	// a pass with a stored track, and a hex of the data for the alarm link
	var trackID int64
	if err := d.SQL.QueryRow(`SELECT COALESCE(MAX(pass_id), 0) FROM tracks`).Scan(&trackID); err != nil {
		t.Fatal(err)
	}
	var linkHex string
	var linkTS int64
	if err := d.SQL.QueryRow(`SELECT hex, first_ts FROM passes WHERE id = ?`, midID).Scan(&linkHex, &linkTS); err != nil {
		t.Fatal(err)
	}
	w := NewWriter(func() string { return path })
	w.db = d
	dist := func(v float64) *float64 { return &v }
	height := dist
	desc := PassPaging{Desc: true, PerPage: PerPage}
	list := func(f PassFilter, pg PassPaging) func(context.Context) (int, error) {
		return func(context.Context) (int, error) {
			l, err := d.ListPasses(bg, f, pg)
			return len(l.Passes), err
		}
	}
	stats := func(rng string, at time.Time) func(context.Context) (int, error) {
		return func(context.Context) (int, error) {
			s, err := d.Stats(bg, at, loc, rng, "")
			return s.Total.Passes, err
		}
	}
	// The first 99 500 overflights of the file: the range "max" of a clock set that far back.
	at100k := time.UnixMilli(lo + int64(float64(hi-lo)*99500/float64(passes)))
	errStop := errors.New("stop")
	type benchCase struct {
		name string
		run  func(context.Context) (int, error)
	}
	cases := []benchCase{
		{"c01 list, newest page", list(PassFilter{}, desc)},
		{"c02 list, page deep in the list (by key)", list(PassFilter{}, PassPaging{Desc: true, PerPage: PerPage, After: &PassKey{mid, midID}})},
		{"c03 list by min_dist_m, OFFSET 400000", list(PassFilter{}, PassPaging{Sort: "min_dist_m", PerPage: PerPage, Page: 4000})},
		{"c04 list by callsign, OFFSET 200000", list(PassFilter{}, PassPaging{Sort: "callsign", Desc: true, PerPage: PerPage, Page: 2000})},
		{"c05 search callsign, no hit", list(PassFilter{Callsign: "zzzz"}, desc)},
		{"c06 search type, no hit", list(PassFilter{Type: "zzzz"}, desc)},
		{"c07 closer+lower 5 km/1000 m (hits)", list(PassFilter{MaxDistM: dist(5000), MaxHeightM: height(1000)}, desc)},
		{"c08 closer+lower 2.5 km/320 m (rare)", list(PassFilter{MaxDistM: dist(2500), MaxHeightM: height(320)}, desc)},
		{"c09 only emergency, only alarm", func(ctx context.Context) (int, error) {
			a, err := list(PassFilter{OnlyEmergency: true}, desc)(ctx)
			if err != nil {
				return a, err
			}
			b, err := list(PassFilter{OnlyAlarm: true}, desc)(ctx)
			return a + b, err
		}},
		{"c10 count up to 10 001 (1 row)", list(PassFilter{}, PassPaging{Desc: true, PerPage: 1})},
		{"c11 FindPass (alarm to pass)", func(context.Context) (int, error) {
			p, err := d.FindPass(linkHex, time.UnixMilli(linkTS))
			return int(p.ID), err
		}},
		{"c12 pass detail and track", func(context.Context) (int, error) {
			if _, err := d.GetPass(trackID); err != nil {
				return 0, err
			}
			if _, err := d.PassAlarms(trackID); err != nil {
				return 0, err
			}
			tr, err := d.PassTrack(trackID)
			return len(tr), err
		}},
		{"c13 alarm list (first page)", func(context.Context) (int, error) {
			a, _, err := w.ListAlarms(AlarmPaging{Desc: true, PerPage: PerPage})
			return len(a), err
		}},
		{"c14 fired alarms, 7 days", func(context.Context) (int, error) {
			a, err := d.alarmTriggers(now.Add(-7*24*time.Hour).UnixMilli(), now.UnixMilli())
			return len(a), err
		}},
		{"c15 fired alarms, all", func(context.Context) (int, error) {
			a, err := d.alarmTriggers(lo, now.UnixMilli())
			return len(a), err
		}},
		{"c16 CSV export, first 5 blocks", func(context.Context) (int, error) {
			n, blocks := 0, 0
			err := d.ExportPasses(bg, PassFilter{}, true, func(p []Pass) error {
				n += len(p)
				if blocks++; blocks == 5 {
					return errStop
				}
				return nil
			})
			if errors.Is(err, errStop) {
				err = nil
			}
			return n, err
		}},
		{"c18 statistics 24 h", stats(Range24h, now)},
		{"c19 statistics 7 d", stats(Range7d, now)},
		{"c20 statistics, 100 000 overflights", stats(RangeMax, at100k)},
		{"c21 statistics 30 d", stats(Range30d, now)},
		{"c22 statistics max", stats(RangeMax, now)},
	}
	fmt.Printf("%-42s %8s %9s %9s %8s %8s\n", "case", "rows", "cold s", "warm s", "heap MB", "peak MB")
	only := os.Getenv("ADSB_PASSBENCH_ONLY")
	for _, c := range cases {
		if !strings.Contains(c.name, only) {
			continue
		}
		secs := make([]float64, runs)
		var rows int
		var heap uint64
		for i := range secs {
			if i == 0 && drop != "" {
				if out, err := osexec.Command("sh", "-c", drop).CombinedOutput(); err != nil {
					t.Fatalf("drop: %v: %s", err, out)
				}
			}
			runtime.GC()
			var peak uint64
			stop, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				tk := time.NewTicker(20 * time.Millisecond)
				defer tk.Stop()
				var m runtime.MemStats
				for {
					select {
					case <-stop:
						return
					case <-tk.C:
						runtime.ReadMemStats(&m)
						if m.HeapInuse > atomic.LoadUint64(&peak) {
							atomic.StoreUint64(&peak, m.HeapInuse)
						}
					}
				}
			}()
			type result struct {
				n   int
				err error
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			res := make(chan result, 1)
			began := time.Now()
			go func() { n, err := c.run(ctx); res <- result{n, err} }()
			var r result
			select {
			case r = <-res:
			case <-time.After(limit + 10*time.Second):
				cancel()
				t.Fatalf("%s: still running after %v, stopped the test", c.name, limit)
			}
			cancel()
			secs[i] = time.Since(began).Seconds()
			close(stop)
			<-done
			if r.err != nil {
				fmt.Printf("%-42s %v after %.1f s\n", c.name, r.err, secs[i])
				secs[i] = -1
				break
			}
			rows = r.n
			if p := atomic.LoadUint64(&peak); p > heap {
				heap = p
			}
		}
		warm := -1.0
		if runs > 1 {
			warm = secs[1]
		}
		fmt.Printf("%-42s %8d %9.2f %9.2f %8.0f %8.0f\n", c.name, rows, secs[0], warm, float64(heap)/1e6, peakRSS())
	}
}

// peakRSS is the highest resident memory of the process in MB (Linux; 0 elsewhere).
func peakRSS() float64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "VmHWM:" {
			kb, _ := strconv.ParseFloat(f[1], 64)
			return kb / 1024
		}
	}
	return 0
}
