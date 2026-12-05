// Command adsbwatchd is the ADSBWatch background service.
// Phase 0 provides only the "record", "stats" and "version" subcommands.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // zone data even where the system has none

	"adsbwatch/internal/record"
)

var version = "dev"

const defaultURL = "http://localhost:8080/data/aircraft.json"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "version", "--version":
		fmt.Println("adsbwatchd", version)
	case "record":
		err = cmdRecord(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "live":
		err = cmdLive(os.Args[2:])
	case "show":
		err = cmdShow(os.Args[2:])
	case "anonymize":
		err = cmdAnonymize(os.Args[2:])
	case "stats":
		err = cmdStats(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage:
  adsbwatchd record [--minutes 30] [--out testdata/] [--url URL] [--interval 1s]
  adsbwatchd serve [--port 8090] [--url URL] [--replay file.ndjson]
  adsbwatchd live [--url URL] [--replay file.ndjson] [--seconds N]
  adsbwatchd show [--url URL] [--watch] [--limit 25] [--file file.ndjson]
  adsbwatchd stats <file.ndjson>...
  adsbwatchd anonymize --in file.ndjson --out new.ndjson [--minutes 10] [--center 50.0,8.0] [--radius-km 0]
  adsbwatchd version`)
}

func cmdRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	minutes := fs.Float64("minutes", 30, "recording duration in minutes (0 = until Ctrl+C)")
	out := fs.String("out", "testdata", "output folder")
	url := fs.String("url", defaultURL, "URL of aircraft.json")
	interval := fs.Duration("interval", time.Second, "poll interval")
	fs.Parse(args)

	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	name := filepath.Join(*out, "recording-"+time.Now().UTC().Format("20060102-150405")+".ndjson")
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	defer f.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("recording from %s to %s", *url, name)
	n, err := record.Run(ctx, f, record.Options{
		URL:      *url,
		Interval: *interval,
		Duration: time.Duration(*minutes * float64(time.Minute)),
		Logf:     log.Printf,
	})
	log.Printf("done: %d polls in %s", n, name)
	if err == nil && n == 0 {
		err = fmt.Errorf("not a single poll succeeded – is the receiver reachable at %s?", *url)
	}
	return err
}

func cmdStats(files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("no file given")
	}
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		es, err := record.Read(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		s, err := record.Summarize(es)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Printf("%s\n  Polls: %d\n  Period: %s – %s\n  Aircraft: max. %d at once (%d with position), %d distinct\n  Ground reports (\"ground\"): %v\n",
			name, s.Entries, s.First.Local().Format("2006-01-02 15:04:05"), s.Last.Local().Format("15:04:05"),
			s.MaxAircraft, s.MaxWithPos, s.Distinct, s.SawGround)
	}
	return nil
}
