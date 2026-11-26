package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/record"
)

// cmdShow fetches aircraft.json (or reads a recording) and prints a table.
func cmdShow(args []string) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	url := fs.String("url", defaultURL, "URL of aircraft.json")
	file := fs.String("file", "", "show the last poll of a recording (.ndjson) instead")
	watch := fs.Bool("watch", false, "refresh every second (Ctrl+C stops)")
	limit := fs.Int("limit", 25, "maximum number of rows")
	fs.Parse(args)

	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		es, err := record.Read(f)
		if err != nil {
			return err
		}
		if len(es) == 0 {
			return fmt.Errorf("%s contains no polls", *file)
		}
		snap, err := adsb.Parse(es[len(es)-1].Body)
		if err != nil {
			return err
		}
		printSnapshot(os.Stdout, snap, *limit, time.UnixMilli(es[len(es)-1].T))
		return nil
	}

	client := &http.Client{Timeout: 2 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		snap, err := fetchSnapshot(ctx, client, *url)
		if *watch {
			fmt.Print("\033[H\033[2J") // clear screen
		}
		if err != nil {
			if !*watch {
				return err
			}
			fmt.Println("receiver not reachable:", err)
		} else {
			printSnapshot(os.Stdout, snap, *limit, time.Now())
		}
		if !*watch {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
}

func fetchSnapshot(ctx context.Context, c *http.Client, url string) (*adsb.Snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return adsb.Parse(b)
}

func printSnapshot(w io.Writer, s *adsb.Snapshot, limit int, at time.Time) {
	withPos := 0
	for i := range s.Aircraft {
		if s.Aircraft[i].HasPos() {
			withPos++
		}
	}
	fmt.Fprintf(w, "As of %s · %d aircraft (%d with position) · %d messages total\n\n",
		at.Local().Format("02.01.2006 15:04:05"), len(s.Aircraft), withPos, s.Messages)
	fmt.Fprintf(w, "%-6s %-8s %9s %12s %5s %9s %10s %5s %s\n",
		"HEX", "CALLSIGN", "ALT ft", "GS km/h (kt)", "TRK", "LAT", "LON", "SEEN", "SOURCE")

	as := append([]adsb.Aircraft(nil), s.Aircraft...)
	sort.SliceStable(as, func(i, j int) bool { return seen(as[i]) < seen(as[j]) })
	for i, a := range as {
		if i >= limit {
			fmt.Fprintf(w, "… and %d more\n", len(as)-limit)
			break
		}
		alt := "-"
		switch {
		case a.Ground:
			alt = "ground"
		case a.AltBaro != nil:
			alt = fmt.Sprintf("%.0f", *a.AltBaro)
		}
		gs := "-"
		if a.GS != nil {
			gs = fmt.Sprintf("%.0f (%.0f)", *a.GS*1.852, *a.GS)
		}
		trk, lat, lon := "-", "no pos.", ""
		if a.Track != nil {
			trk = fmt.Sprintf("%.0f°", *a.Track)
		}
		if a.HasPos() {
			lat, lon = fmt.Sprintf("%.4f", *a.Lat), fmt.Sprintf("%.4f", *a.Lon)
		}
		src := []string{"ADS-B"}
		if a.MLAT {
			src = []string{"MLAT"}
		} else if a.TISB {
			src = []string{"TIS-B"}
		}
		fmt.Fprintf(w, "%-6s %-8s %9s %12s %5s %9s %10s %4.0fs %s\n",
			a.Hex, a.Flight, alt, gs, trk, lat, lon, seen(a), strings.Join(src, ""))
	}
}

func seen(a adsb.Aircraft) float64 {
	if a.Seen == nil {
		return 9999
	}
	return *a.Seen
}
