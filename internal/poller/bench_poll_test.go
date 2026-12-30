package poller

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/figures/count"
	"adsbwatch/internal/tracker"
)

// pollRec is one answer: when it arrived and the receiver's time and message counter in it.
type pollRec struct {
	recv time.Time
	now  float64
	msgs int64
}

// TestPollBench measures the poll rhythm against a real receiver (round 2, step 2h, F19 b
// and F23). Opt-in: ADSB_POLLBENCH_URL=<aircraft.json>, ADSB_POLLBENCH_MIN = minutes per
// mode (default 5). Mode "service" is the poller of the service with its handler (tracker
// and counter, as cmd/adsbwatchd/serve.go): it asks on a fixed beat of its own clock, skipping
// the beats missed while a request runs. Mode "fixed" does the same with a plain ticker.
func TestPollBench(t *testing.T) {
	url := os.Getenv("ADSB_POLLBENCH_URL")
	if url == "" {
		t.Skip("set ADSB_POLLBENCH_URL")
	}
	min := 5.0
	if s := os.Getenv("ADSB_POLLBENCH_MIN"); s != "" {
		var err error
		if min, err = strconv.ParseFloat(s, 64); err != nil {
			t.Fatal(err)
		}
	}
	span := time.Duration(min * float64(time.Minute))
	const interval = time.Second

	// service
	var mu sync.Mutex
	var recs []pollRec
	var work []time.Duration // handler time (tracker and counter)
	tr := tracker.New(tracker.Config{})
	fc := count.New()
	fc.Interval = func() time.Duration { return interval }
	p := NewHTTP(url, func(s *adsb.Snapshot, recv time.Time) {
		start := time.Now()
		tr.Update(s, recv)
		fc.FeedAircraft(s, recv)
		mu.Lock()
		work = append(work, time.Since(start))
		recs = append(recs, pollRec{recv, s.Now, s.Messages})
		mu.Unlock()
	})
	p.SetInterval(interval)
	ctx, cancel := context.WithTimeout(context.Background(), span)
	p.Run(ctx)
	cancel()
	st := p.Status()
	report("service", recs, st.Failures)
	sort.Slice(work, func(i, j int) bool { return work[i] < work[j] })
	if n := len(work); n > 0 {
		fmt.Printf("  handler (tracker+counter) ms: p50 %.1f  p90 %.1f  max %.1f\n", ms(work[n/2]), ms(work[n*9/10]), ms(work[n-1]))
	}

	// fixed beat
	recs = nil
	var fails int64
	client := &http.Client{Timeout: 2 * time.Second}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	end := time.Now().Add(span)
	busy := make(chan struct{}, 1)
	var wg sync.WaitGroup
	for now := range tick.C {
		if now.After(end) {
			break
		}
		select {
		case busy <- struct{}{}:
		default:
			continue // the last request still runs
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-busy }()
			resp, err := client.Get(url)
			if err != nil {
				mu.Lock()
				fails++
				mu.Unlock()
				return
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			var s *adsb.Snapshot
			if err == nil {
				s, err = adsb.Parse(body)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fails++
				return
			}
			recs = append(recs, pollRec{time.Now(), s.Now, s.Messages})
		}()
	}
	wg.Wait()
	report("fixed", recs, fails)
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// report prints the rhythm of recs: periods, steps of the receiver's "now" (1 s = no
// document missed, 2 s = one missed, 0 = the same document twice) and the messages a gap
// of more than three intervals would drop (count.go, gapPolls).
func report(mode string, recs []pollRec, fails int64) {
	sort.Slice(recs, func(i, j int) bool { return recs[i].recv.Before(recs[j].recv) })
	if len(recs) < 2 {
		fmt.Printf("%s: only %d answers, %d failures\n", mode, len(recs), fails)
		return
	}
	var periods []float64
	steps := map[int]int{}
	var missed, docs int
	var gapMsgs, allMsgs int64
	for i := 1; i < len(recs); i++ {
		a, b := recs[i-1], recs[i]
		periods = append(periods, b.recv.Sub(a.recv).Seconds())
		dn := b.now - a.now
		k := int(math.Round(dn))
		if k > 3 {
			k = 3
		}
		steps[k]++
		if k >= 1 {
			docs++
			missed += int(math.Round(dn)) - 1
		}
		if b.msgs >= a.msgs {
			allMsgs += b.msgs - a.msgs
			if dn > 3 {
				gapMsgs += b.msgs - a.msgs
			}
		}
	}
	sort.Float64s(periods)
	n := len(periods)
	var sum float64
	for _, x := range periods {
		sum += x
	}
	span := recs[len(recs)-1].recv.Sub(recs[0].recv).Seconds()
	fmt.Printf("%s: %d answers in %.0f s, %d failures; period s: mean %.3f  p50 %.3f  p90 %.3f  p99 %.3f  max %.3f\n",
		mode, len(recs), span, fails, sum/float64(n), periods[n/2], periods[n*9/10], periods[n*99/100], periods[n-1])
	share := 0.0
	if docs+missed > 0 {
		share = float64(missed) / float64(docs+missed) * 100
	}
	fmt.Printf("  receiver now step: 0 s %d, 1 s %d, 2 s %d, 3+ s %d; documents missed %d of %d (%.1f %%)\n",
		steps[0], steps[1], steps[2], steps[3], missed, docs+missed, share)
	gp := 0.0
	if allMsgs > 0 {
		gp = float64(gapMsgs) / float64(allMsgs) * 100
	}
	fmt.Printf("  messages in steps over 3 s (dropped by the gap rule): %d of %d (%.2f %%)\n", gapMsgs, allMsgs, gp)
}
