package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
)

// cmdLive runs poller + tracker and prints one status line per second.
func cmdLive(args []string) error {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	url := fs.String("url", defaultURL, "URL of aircraft.json")
	replay := fs.String("replay", "", "replay a recording (.ndjson) instead of polling the receiver")
	seconds := fs.Int("seconds", 0, "stop after N seconds (0 = until Ctrl+C)")
	fs.Parse(args)

	tr := tracker.New(tracker.Config{})
	h := func(s *adsb.Snapshot, recv time.Time) { tr.Update(s, recv) }
	var p *poller.Poller
	if *replay != "" {
		f, err := os.Open(*replay)
		if err != nil {
			return err
		}
		es, err := record.Read(f)
		f.Close()
		if err != nil {
			return err
		}
		p = poller.New(record.NewReplayFetcher(es), h)
	} else {
		p = poller.NewHTTP(*url, h)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *seconds > 0 {
		var c context.CancelFunc
		ctx, c = context.WithTimeout(ctx, time.Duration(*seconds)*time.Second)
		defer c()
	}
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-tick.C:
			fmt.Println(statusLine(p.Status(), tr.All(), time.Now()))
		}
	}
}

func statusLine(st poller.Status, all []tracker.Track, now time.Time) string {
	withPos, fresh, trail := 0, 0, 0
	for i := range all {
		if all[i].HasPos() {
			withPos++
		}
		if all[i].PosFresh(now) {
			fresh++
		}
		trail += len(all[i].Trail)
	}
	state := "ONLINE"
	switch {
	case !st.Online && st.Polls == 0:
		state = "starting …"
	case !st.Online:
		state = "OFFLINE (" + i18n.Unpack(i18n.Default, st.LastError) + ")"
	}
	avg := 0
	if len(all) > 0 {
		avg = trail / len(all)
	}
	return fmt.Sprintf("%s · %d aircraft · %d with position (%d current) · avg %d trail points · %.0f msg/s · polls %d, failures %d",
		state, len(all), withPos, fresh, avg, st.MsgPerSec, st.Polls, st.Failures)
}
