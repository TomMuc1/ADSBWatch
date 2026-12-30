package store

import (
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/zone"
)

// TestRealRun replays a recording with a simulated clock through tracker, overflight
// machine and writer into a real database file, and reports memory and database size.
// Opt-in, because it needs a long recording and the house position:
//
//	ADSB_REALRUN=testdata/recording-….ndjson ADSB_REALRUN_DB=/tmp/x.db \
//	ADSB_HOUSE_LAT=… ADSB_HOUSE_LON=… [ADSB_ZONE_KM=3 ADSB_ZONE_TO_M=1500] \
//	go test ./internal/store -run TestRealRun -v
func TestRealRun(t *testing.T) {
	in, out := os.Getenv("ADSB_REALRUN"), os.Getenv("ADSB_REALRUN_DB")
	if in == "" || out == "" {
		t.Skip("set ADSB_REALRUN and ADSB_REALRUN_DB")
	}
	env := func(k string, def float64) float64 {
		if v, err := strconv.ParseFloat(os.Getenv(k), 64); err == nil {
			return v
		}
		return def
	}
	p := zone.Params{HouseLat: env("ADSB_HOUSE_LAT", 0), HouseLon: env("ADSB_HOUSE_LON", 0),
		RadiusM: env("ADSB_ZONE_KM", 3) * 1000, HeightFromM: env("ADSB_ZONE_FROM_M", 0), HeightToM: env("ADSB_ZONE_TO_M", 1500)}
	if p.HouseLat == 0 || p.HouseLon == 0 {
		t.Fatal("set ADSB_HOUSE_LAT and ADSB_HOUSE_LON")
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	es, err := record.Read(f)
	f.Close()
	if err != nil || len(es) == 0 {
		t.Fatalf("read: %v", err)
	}
	os.Remove(out)
	heap := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	tr := tracker.New(tracker.Config{})
	m := zone.New()
	w := NewWriter(func() string { return out })
	w.House = func() (float64, float64, bool) { return p.HouseLat, p.HouseLon, true }
	clock := time.UnixMilli(es[0].T)
	w.Now = func() time.Time { return clock }
	base := heap()
	var peak uint64
	passes, samples, maxPending := 0, 0, 0
	add := func(evs []zone.Event) {
		for _, e := range evs {
			if e.Kind == zone.Started {
				passes++
			}
			samples += len(e.Samples)
		}
		w.Add(evs)
	}
	for i, en := range es {
		snap, err := adsb.Parse(en.Body)
		if err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Second)
		tr.Update(snap, clock)
		add(m.Tick(tr.All(), clock, p))
		if n := m.Pending(); n > maxPending {
			maxPending = n
		}
		if i%300 == 0 {
			if h := heap(); h > peak {
				peak = h
			}
		}
	}
	if h := heap(); h > peak {
		peak = h
	}
	// No more data: let every flight run into "lost" (LostAfter) and close.
	for i := 0; i < 6*60; i++ {
		clock = clock.Add(time.Second)
		add(m.Tick(tr.All(), clock, p))
	}
	add(m.CloseAll(clock))
	if err := w.Close(clock); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d polls, zone %.0f km / %.0f–%.0f m: %d passes, %d positions, max %d aircraft with history",
		len(es), p.RadiusM/1000, p.HeightFromM, p.HeightToM, passes, samples, maxPending)
	t.Logf("heap above baseline: peak %.1f MB; database %.1f MB (%.0f bytes/position)",
		float64(peak-base)/1e6, float64(st.Size())/1e6, float64(st.Size())/float64(max(samples, 1)))
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
