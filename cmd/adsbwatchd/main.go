// Command adsbwatchd is the ADSBWatch background service.
// "serve" is the service itself, the other subcommands are for development and for looking at data.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata" // zone data even where the system has none

	"adsbwatch/internal/record"
)

var version = "dev"

const defaultURL = "http://localhost:8080/data/aircraft.json"

func main() {
	// Before an installer can put another file there: Linux would then name one that is gone.
	program, _ := os.Executable()
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "version", "--version":
		fmt.Println("adsbwatchd", version)
	case "schema":
		err = cmdSchema(os.Args[2:], os.Stdout)
	case "update":
		err = cmdUpdate(os.Args[2:])
	case "record":
		err = cmdRecord(os.Args[2:])
	case "capture":
		err = cmdCapture(os.Args[2:])
	case "serve":
		if err = cmdServe(os.Args[2:]); err == errRestart {
			// The same process with the same number: the service manager need not start another one.
			err = fmt.Errorf("restart: %w", syscall.Exec(program, os.Args, os.Environ()))
		}
	case "live":
		err = cmdLive(os.Args[2:])
	case "show":
		err = cmdShow(os.Args[2:])
	case "anonymize":
		err = cmdAnonymize(os.Args[2:])
	case "stats":
		err = cmdStats(os.Args[2:])
	case "figures":
		err = cmdFigures(os.Args[2:])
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
  adsbwatchd capture --base http://HOST:8080 --out DIR [--min_free_gb 10]
  adsbwatchd serve [--port 8090] [--url URL] [--replay file.ndjson]
  adsbwatchd live [--url URL] [--replay file.ndjson] [--seconds N]
  adsbwatchd show [--url URL] [--watch] [--limit 25] [--file file.ndjson]
  adsbwatchd stats <file.ndjson>...
  adsbwatchd figures [--house 50.0,8.0] [--minutes] <recording.ndjson[.gz]>...
  adsbwatchd anonymize --in file.ndjson --out new.ndjson [--minutes 10] [--center 50.0,8.0] [--radius_km 0]
  adsbwatchd schema [--config_dir DIR]
  adsbwatchd update [--version 2.1.0] [--repair]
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

// cmdCapture records aircraft.json, stats.json, receiver.json and status.json
// into daily gzip files until stopped (SPEC 3).
func cmdCapture(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ExitOnError)
	base := fs.String("base", "", "receiver base URL, e.g. http://192.168.1.10:8080")
	out := fs.String("out", "", "output folder")
	minFree := fs.Float64("min_free_gb", 10, "stop when less disk space is free (GB)")
	fs.Parse(args)
	if *base == "" || *out == "" {
		return fmt.Errorf("--base and --out are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	keepAwake()
	log.Printf("capture %s from %s into %s", version, *base, *out)
	err := record.Capture(ctx, record.CaptureOptions{
		Base:    *base,
		Dir:     *out,
		MinFree: uint64(*minFree * (1 << 30)),
		Logf:    log.Printf,
	})
	if errors.Is(err, record.ErrLowDisk) {
		log.Printf("capture stopped: %v", err)
		return nil // a normal end: the service is not restarted
	}
	if err == nil {
		log.Printf("capture stopped")
	}
	return err
}

// keepAwake keeps a Mac from idle sleep while this process runs.
func keepAwake() {
	if runtime.GOOS != "darwin" {
		return
	}
	c := exec.Command("/usr/bin/caffeinate", "-i", "-s", "-w", strconv.Itoa(os.Getpid()))
	if err := c.Start(); err != nil {
		log.Printf("caffeinate: %v", err)
		return
	}
	go c.Wait()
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
