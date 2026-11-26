package tracker_test

import (
	"context"
	"os"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
)

// Integration: replay real recorded data through poller and tracker.
func TestReplaySample(t *testing.T) {
	f, err := os.Open("../../testdata/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	es, err := record.Read(f)
	if err != nil || len(es) == 0 {
		t.Fatalf("read: %d entries, err=%v", len(es), err)
	}
	tr := tracker.New(tracker.Config{})
	clock := time.UnixMilli(es[0].T)
	p := poller.New(record.NewReplayFetcher(es), func(s *adsb.Snapshot, recv time.Time) { tr.Update(s, recv) })
	p.Interval = time.Millisecond
	p.Now = func() time.Time { clock = clock.Add(time.Second); return clock }
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := p.Status()
	if st.Polls != int64(len(es)) || st.Failures != 0 || !st.Online {
		t.Errorf("status %+v", st)
	}
	all := tr.All()
	if len(all) < 50 {
		t.Fatalf("only %d aircraft tracked", len(all))
	}
	maxTrail := 0
	for _, a := range all {
		if len(a.Trail) > maxTrail {
			maxTrail = len(a.Trail)
		}
	}
	if maxTrail < 20 {
		t.Errorf("longest trail only %d points", maxTrail)
	}
	t.Logf("%d aircraft, longest trail %d, %.0f msg/s", len(all), maxTrail, st.MsgPerSec)
}
