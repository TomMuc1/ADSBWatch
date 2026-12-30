package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/count"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// cmdFigures plays recordings through the counter of the core v2 as fast as they can be
// read, with the times of the recording, and prints the figures per hour (UTC). It reads
// the files of "record" (aircraft.json only) and of "capture" (all four files, also .gz),
// line by line, so a recording of a week does not have to fit into memory. With --db the
// blocks also go through store.Writer into a metrics.db, as in the service, with the clock of
// the recording; like the service at its start, the counter goes on with the periods of the
// file still open at the time of the first line, so two runs on one file are a restart. With
// --switch every file after the first comes from another receiver (as a changed address).
func cmdFigures(args []string) error {
	fs := flag.NewFlagSet("figures", flag.ExitOnError)
	house := fs.String("house", "", "place for the range without receiver.json, e.g. 50.0,8.0")
	minutes := fs.Bool("minutes", false, "print the minutes as well")
	dbPath := fs.String("db", "", "also write the figures into this metrics.db (created if missing)")
	switched := fs.Bool("switch", false, "every file after the first comes from another receiver")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return fmt.Errorf("no recording given")
	}
	return runFigures(os.Stdout, fs.Args(), *house, *minutes, *dbPath, *switched)
}

func runFigures(out io.Writer, files []string, house string, minutes bool, dbPath string, switched bool) error {
	c := count.New()
	if house != "" {
		lat, lon, err := parsePlace(house)
		if err != nil {
			return err
		}
		c.House = func() (float64, float64, bool) { return lat, lon, true }
	}
	var fw *figuresDB
	if dbPath != "" {
		fw = newFiguresDB(dbPath)
	}
	var all []*figures.Block
	var lines, bad int
	var last time.Time
	for i, name := range files {
		if switched && i > 0 {
			c.NewSource()
		}
		n, b, err := playFile(name, c, func(t time.Time) {
			last = t
			closed := c.Closed(t)
			all = append(all, closed...)
			if fw != nil {
				fw.add(t, c, closed)
			}
		})
		lines += n
		bad += b
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	closed := append(c.Closed(last), c.End()...)
	all = append(all, closed...)
	fmt.Fprintf(out, "%d lines, %d not readable\n", lines, bad)
	printFigures(out, all, minutes)
	if fw != nil {
		return fw.close(out, last, closed)
	}
	return nil
}

// figuresDB writes the blocks of a replay into a metrics.db the way serve does: the ended
// periods at once, the open ones once a minute, written at the interval of the Pi.
type figuresDB struct {
	path, passes string
	w            *store.Writer
	clock        atomic.Pointer[time.Time] // of the replay; the writer asks for it in the background
	openWritten  time.Time
	started      bool
	lines        int
	peak         uint64
}

func newFiguresDB(path string) *figuresDB {
	f := &figuresDB{path: path}
	f.clock.Store(&time.Time{})
	// The writer also keeps an overflight database; a replay has no passes, so it is a
	// scratch file next to metrics.db, removed at the end.
	f.passes = path + "-passes.db"
	f.w = store.NewWriter(func() string { return f.passes })
	f.w.OpenMetrics = func(string) (*store.DB, error) { return store.OpenMetrics(path) }
	f.w.Now = func() time.Time { return *f.clock.Load() }
	f.w.FlushEvery = time.Hour // the interval on Linux (platform_linux.go), whatever this computer is
	f.w.FlushOnRead = 0
	return f
}

func (f *figuresDB) add(t time.Time, c *count.Counter, closed []*figures.Block) {
	f.clock.Store(&t)
	if !f.started {
		// as serve at its start: write what waits, go on with the periods still open
		f.started = true
		c.Stored = func(ts, span int64) (*figures.Block, error) { return storedBlock(f.w, ts, span) }
		if err := f.w.Flush(t); err != nil {
			fmt.Fprintf(os.Stderr, "database: %v\n", err)
		}
		if bs, err := f.w.LoadOpen(t); err != nil {
			fmt.Fprintf(os.Stderr, "figures: %v\n", err)
		} else {
			c.Resume(bs)
		}
		f.w.StartCounting(t)
	}
	f.w.AddBlocks(closed)
	if d := t.Sub(f.openWritten); d >= time.Minute || d < 0 {
		f.openWritten = t
		f.w.AddBlocks(c.Open())
	}
	if err := f.w.Tick(t); err != nil {
		fmt.Fprintf(os.Stderr, "database: %v\n", err)
	}
	if f.lines++; f.lines%10000 == 1 {
		f.sampleHeap()
	}
}

func (f *figuresDB) sampleHeap() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc > f.peak {
		f.peak = ms.HeapAlloc
	}
}

// close writes the last blocks, removes the scratch overflight database and prints size,
// rows per table and the highest heap seen.
func (f *figuresDB) close(out io.Writer, last time.Time, closed []*figures.Block) error {
	f.sampleHeap()
	if !last.IsZero() {
		f.clock.Store(&last)
	}
	f.w.AddBlocks(closed)
	err := f.w.Close(*f.clock.Load())
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(f.passes + s)
	}
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	st, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	db, err := store.OpenMetrics(f.path)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.SQL.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, n)
	}
	rows.Close()
	fmt.Fprintf(out, "\n%s: %d bytes, heap peak %.1f MB\n", filepath.Base(f.path), st.Size(), float64(f.peak)/1e6)
	for _, t := range tables {
		var n int64
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM "` + t + `"`).Scan(&n); err != nil {
			return err
		}
		fmt.Fprintf(out, "  %-20s %10d rows\n", t, n)
	}
	return nil
}

func parsePlace(s string) (lat, lon float64, err error) {
	parts := strings.Split(s, ",")
	if len(parts) == 2 {
		if lat, err = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); err == nil {
			lon, err = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		}
	}
	if len(parts) != 2 || err != nil {
		return 0, 0, fmt.Errorf("place %q: expected lat,lon", s)
	}
	return lat, lon, nil
}

// playFile feeds one recording to c and calls after with the time of every line fed.
func playFile(name string, c *count.Counter, after func(time.Time)) (lines, bad int, err error) {
	f, err := os.Open(name)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(name, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return 0, 0, err
		}
		defer gz.Close()
		r = gz
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		lines++
		var l struct {
			T    int64           `json:"t"`
			Src  string          `json:"src"`
			Body json.RawMessage `json:"body"`
			Err  string          `json:"err"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.T == 0 {
			bad++
			continue
		}
		if l.Err != "" || len(l.Body) == 0 {
			continue // a failed request: nothing to count
		}
		src := count.Source(l.Src)
		if src == "" {
			src = count.Aircraft
		}
		t := time.UnixMilli(l.T)
		if c.Feed(src, l.Body, t) != nil {
			bad++
			continue
		}
		after(t)
	}
	// A file cut off by a power failure ends early; what was read counts.
	if err := sc.Err(); err != nil && err != io.ErrUnexpectedEOF {
		return lines, bad, err
	}
	return lines, bad, nil
}

// printFigures prints the hours (and with minutes also the minutes) in time order, with
// the sums of all hours at the end.
func printFigures(w io.Writer, bs []*figures.Block, minutes bool) {
	sort.Slice(bs, func(i, j int) bool {
		if bs[i].TS != bs[j].TS {
			return bs[i].TS < bs[j].TS
		}
		return bs[i].Span > bs[j].Span // the hour before its first minute
	})
	fmt.Fprintf(w, "%-17s %4s %9s %7s %7s %5s %5s %5s %8s %6s %4s %4s %7s %7s\n", "UTC", "min", "messages",
		"pos_ads", "pos_mla", "ac", "adsb", "mlat", "range_km", "hist", "1msg", "1pos", "ac_avg", "signal")
	total := figures.NewBlock(0, figures.Hour)
	hours := 0
	for _, b := range bs {
		if b.Span == figures.Minute && !minutes {
			continue
		}
		label := time.Unix(b.TS, 0).UTC().Format("2006-01-02 15:04")
		if b.Span == figures.Minute {
			label = "  " + label[11:]
		}
		var grp [3]int
		for _, a := range b.Ac {
			grp[a.Grp]++
		}
		var hist int64
		for _, n := range b.Hist {
			hist += n
		}
		rng := "-"
		if !math.IsNaN(b.RangeMaxM) {
			rng = fmt.Sprintf("%.1f", b.RangeMaxM/1000)
		}
		fmt.Fprintf(w, "%-17s %4d %9d %7d %7d %5d %5d %5d %8s %6d %4d %4d %7s %7s\n", label, b.Minutes(), b.Messages,
			b.PosADSB, b.PosMLAT, len(b.Ac), grp[figures.ADSB], grp[figures.MLAT], rng, hist, b.SingleMsg, b.SinglePos,
			mean(b.Vals[metrics.Aircraft]), mean(b.Vals[metrics.Signal]))
		if b.Span != figures.Minute {
			total.Add(b)
			hours++
		}
	}
	if hours > 1 {
		var grp [3]int
		for _, a := range total.Ac {
			grp[a.Grp]++
		}
		fmt.Fprintf(w, "%-17s %4d %9d %7d %7d %5d %5d %5d\n", fmt.Sprintf("all %d hours", hours), total.Minutes(),
			total.Messages, total.PosADSB, total.PosMLAT, len(total.Ac), grp[figures.ADSB], grp[figures.MLAT])
	}
}

func mean(v figures.Val) string {
	if v.N == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v.Sum/float64(v.N))
}
