package store

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// TestConvertBench measures the conversion of a large metrics.db of version 1.x (round 2,
// step 2h, C3). Opt-in: ADSB_CONVBENCH_DB=<metrics.db of 1.x>; the file is copied next to
// itself (…bench.db, removed at the end) and converted there; ADSB_CONVBENCH_END=YYYY-MM-DDTHH:MM
// (UTC) is "now" of the conversion, default now.
func TestConvertBench(t *testing.T) {
	src := os.Getenv("ADSB_CONVBENCH_DB")
	if src == "" {
		t.Skip("set ADSB_CONVBENCH_DB")
	}
	now := time.Now()
	if e := os.Getenv("ADSB_CONVBENCH_END"); e != "" {
		var err error
		if now, err = time.Parse("2006-01-02T15:04", e); err != nil {
			t.Fatal(err)
		}
	}
	dst := src + ".bench.db"
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, s := range []string{"", "-wal", "-shm"} {
			os.Remove(dst + s)
		}
	}()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.UTC
	}
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse
	var peak uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(10 * time.Millisecond)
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
	start := time.Now()
	d, err := OpenMetrics(dst)
	if err != nil {
		t.Fatal(err)
	}
	opened := time.Since(start)
	res, err := d.ConvertOld(loc, now)
	total := time.Since(start)
	close(stop)
	<-done
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	p := atomic.LoadUint64(&peak)
	if p < base {
		p = base
	}
	st, _ := os.Stat(src)
	fmt.Printf("convert bench %s (%.0f MB), %s/%s: open+migrate %.1f s, all %.1f s, peak heap %.1f MB, %+v\n",
		src, float64(st.Size())/1e6, runtime.GOOS, runtime.GOARCH, opened.Seconds(), total.Seconds(),
		float64(p-base)/1e6, res)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
