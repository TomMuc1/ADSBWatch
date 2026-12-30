package record

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Capture records all four receiver files over a long period, as the basis for
// checking the numbers of version 2 (SPEC 3).
//
// File format: one gzip file per local day and start, named
// YYYY-MM-DD_HHMMSS.ndjson.gz. Every line is one poll:
//
//	{"t":<unix ms>,"src":"aircraft","body":{...}}
//	{"t":<unix ms>,"src":"stats","err":"HTTP 503"}
//
// The gzip stream is closed and a new member started every FlushEvery, so after a
// power failure at most that much is lost and the file stays readable (gzip
// readers read concatenated members). A restart always opens a new file.

// Source is one receiver file and how often it is polled.
type Source struct {
	Name  string // "aircraft", "stats", "receiver", "status"
	Path  string // appended to the base URL
	Every time.Duration
	// AtSecond, if >= 0, polls once per clock minute at this second (stats.json,
	// as the app does) instead of every Every.
	AtSecond int
	Timeout  time.Duration
}

// DefaultSources are the files and intervals of the app (dump1090-fa / PiAware).
func DefaultSources() []Source {
	return []Source{
		{Name: "aircraft", Path: "/data/aircraft.json", Every: time.Second, AtSecond: -1, Timeout: 2 * time.Second},
		{Name: "stats", Path: "/data/stats.json", AtSecond: 30, Timeout: 5 * time.Second},
		{Name: "receiver", Path: "/data/receiver.json", Every: time.Hour, AtSecond: -1, Timeout: 5 * time.Second},
		{Name: "status", Path: "/status.json", Every: 5 * time.Second, AtSecond: -1, Timeout: 5 * time.Second},
	}
}

// CaptureLine is one line of a capture file.
type CaptureLine struct {
	T    int64           `json:"t"`
	Src  string          `json:"src"`
	Body json.RawMessage `json:"body,omitempty"`
	Err  string          `json:"err,omitempty"`
}

// CaptureOptions configure Capture.
type CaptureOptions struct {
	Base        string // e.g. http://192.168.1.10:8080
	Dir         string
	Sources     []Source      // default DefaultSources()
	FlushEvery  time.Duration // default 1 min
	MinFree     uint64        // stop when less is free on Dir (bytes); 0 = no check
	ReportEvery time.Duration // log a summary; default 10 min

	Now      func() time.Time                 // default time.Now
	FreeFunc func(dir string) (uint64, error) // default FreeBytes
	Logf     func(format string, args ...interface{})
}

// ErrLowDisk is returned when the free space fell below MinFree.
var ErrLowDisk = errors.New("free disk space below limit")

// FreeBytes returns the space available to the user on the volume of dir.
func FreeBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// Capture polls until ctx is cancelled (nil error) or the disk gets full (ErrLowDisk).
func Capture(ctx context.Context, o CaptureOptions) error {
	if o.Sources == nil {
		o.Sources = DefaultSources()
	}
	if o.FlushEvery <= 0 {
		o.FlushEvery = time.Minute
	}
	if o.ReportEvery <= 0 {
		o.ReportEvery = 10 * time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FreeFunc == nil {
		o.FreeFunc = FreeBytes
	}
	if o.Logf == nil {
		o.Logf = func(string, ...interface{}) {}
	}
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return err
	}
	if err := checkFree(o); err != nil {
		return err
	}
	o.Base = strings.TrimRight(o.Base, "/")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan CaptureLine, 256)
	var wg sync.WaitGroup
	for _, s := range o.Sources {
		wg.Add(1)
		go func(s Source) {
			defer wg.Done()
			pollSource(ctx, o, s, lines)
		}(s)
	}
	go func() { wg.Wait(); close(lines) }()

	w := &dayWriter{dir: o.Dir, now: o.Now, logf: o.Logf}
	defer w.close()
	flush := time.NewTicker(o.FlushEvery)
	defer flush.Stop()
	report := time.NewTicker(o.ReportEvery)
	defer report.Stop()
	ok, failed := map[string]int{}, map[string]int{}
	var result error
	for {
		select {
		case l, open := <-lines:
			if !open {
				return result
			}
			if err := w.write(l); err != nil {
				o.Logf("write failed: %v", err)
				result = err
				cancel()
			}
			if l.Err == "" {
				ok[l.Src]++
			} else {
				failed[l.Src]++
			}
		case <-flush.C:
			if err := w.flush(); err != nil {
				o.Logf("flush failed: %v", err)
			}
			if err := checkFree(o); err != nil {
				o.Logf("stopping: %v", err)
				result = err
				cancel()
			}
		case <-report.C:
			var parts []string
			for _, s := range o.Sources {
				parts = append(parts, fmt.Sprintf("%s %d ok/%d failed", s.Name, ok[s.Name], failed[s.Name]))
			}
			o.Logf("last %s: %s (file %s)", o.ReportEvery, strings.Join(parts, ", "), filepath.Base(w.name))
			ok, failed = map[string]int{}, map[string]int{}
		}
	}
}

func checkFree(o CaptureOptions) error {
	if o.MinFree == 0 {
		return nil
	}
	free, err := o.FreeFunc(o.Dir)
	if err != nil {
		return fmt.Errorf("free disk space: %w", err)
	}
	if free < o.MinFree {
		return fmt.Errorf("%w: %d MB free, limit %d MB", ErrLowDisk, free>>20, o.MinFree>>20)
	}
	return nil
}

// pollSource polls one file sequentially (never overlapping) and sends every
// result, success or failure, to out.
func pollSource(ctx context.Context, o CaptureOptions, s Source, out chan<- CaptureLine) {
	client := &http.Client{Timeout: s.Timeout}
	url := o.Base + s.Path
	fails := 0
	next := time.Now() // fixed grid: late wake-ups do not add up (as the app's ticker)
	for {
		if s.AtSecond < 0 {
			if !sleepCtx(ctx, time.Until(next)) {
				return
			}
		} else {
			now := o.Now()
			next := now.Truncate(time.Minute).Add(time.Duration(s.AtSecond) * time.Second)
			if !next.After(now) {
				next = next.Add(time.Minute)
			}
			if !sleepCtx(ctx, next.Sub(now)) {
				return
			}
		}
		body, code, err := fetch(ctx, client, url)
		if ctx.Err() != nil {
			return
		}
		l := CaptureLine{T: o.Now().UnixMilli(), Src: s.Name}
		var buf bytes.Buffer
		switch {
		case err != nil:
			l.Err = err.Error()
		case code != http.StatusOK:
			l.Err = fmt.Sprintf("HTTP %d", code)
		case json.Compact(&buf, body) != nil:
			l.Err = "invalid JSON"
		default:
			l.Body = buf.Bytes()
		}
		if l.Err != "" {
			fails++
			if fails == 1 {
				o.Logf("%s: failing: %s", s.Name, l.Err)
			}
		} else if fails > 0 {
			o.Logf("%s: back after %d failed polls", s.Name, fails)
			fails = 0
		}
		select {
		case out <- l:
		case <-ctx.Done():
			return
		}
		if s.AtSecond < 0 {
			now := time.Now()
			if l.Err != "" && s.Every > time.Minute {
				next = now.Add(time.Minute) // receiver.json: retry soon, as the app does
			} else {
				next = next.Add(s.Every)
				for !next.After(now) { // a poll took longer than the interval: skip, never overlap
					next = next.Add(s.Every)
				}
			}
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// dayWriter writes to one gzip file per local day; a new process always starts a
// new file.
type dayWriter struct {
	dir  string
	now  func() time.Time
	logf func(format string, args ...interface{})

	day  string
	name string
	f    *os.File
	gz   *gzip.Writer
}

func (w *dayWriter) write(l CaptureLine) error {
	t := time.UnixMilli(l.T)
	if day := t.Format("2006-01-02"); day != w.day || w.f == nil {
		w.close()
		w.day = day
		w.name = filepath.Join(w.dir, t.Format("2006-01-02_150405")+".ndjson.gz")
		f, err := os.OpenFile(w.name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		w.f, w.gz = f, gzip.NewWriter(f)
		w.logf("writing %s", w.name)
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if _, err := w.gz.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// flush ends the current gzip member, syncs the file and starts a new member.
func (w *dayWriter) flush() error {
	if w.f == nil {
		return nil
	}
	if err := w.gz.Close(); err != nil {
		return err
	}
	if err := w.f.Sync(); err != nil {
		return err
	}
	w.gz = gzip.NewWriter(w.f)
	return nil
}

func (w *dayWriter) close() {
	if w.f == nil {
		return
	}
	w.gz.Close()
	w.f.Sync()
	w.f.Close()
	w.f, w.gz = nil, nil
}
