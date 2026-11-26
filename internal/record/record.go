// Package record captures real aircraft.json responses to disk and reads them
// back for tests and replay (SPEC section 3).
//
// File format: NDJSON, one object per line: {"t":<unix ms>,"body":<aircraft.json>}.
package record

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Entry is one recorded poll result.
type Entry struct {
	T    int64           `json:"t"` // local receive time, unix ms
	Body json.RawMessage `json:"body"`
}

// Options configure Run.
type Options struct {
	URL      string
	Interval time.Duration // poll interval, default 1s
	Duration time.Duration // 0 = until ctx is cancelled
	Timeout  time.Duration // per request, default 2s
	Logf     func(format string, args ...interface{})
}

// Candidates returns the URLs to try for a configured aircraft.json URL: the URL
// itself, then the dump1090-fa (/skyaware) and readsb (/tar1090) locations, each
// with the given port and with port 80 (SPEC 3). No URL appears twice.
func Candidates(raw string) []string {
	out := []string{raw}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return out
	}
	seen := map[string]bool{raw: true}
	for _, path := range []string{"/skyaware/data/aircraft.json", "/tar1090/data/aircraft.json"} {
		alt := *u
		alt.Path = path
		for _, host := range []string{u.Host, strings.TrimSuffix(u.Host, ":"+u.Port())} { // second: port 80
			alt.Host = host
			if c := alt.String(); !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func fetch(ctx context.Context, c *http.Client, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return b, resp.StatusCode, err
}

// Run polls sequentially (never overlapping) and writes entries to w.
// It returns the number of entries written.
func Run(ctx context.Context, w io.Writer, o Options) (int, error) {
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 2 * time.Second
	}
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	if o.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Duration)
		defer cancel()
	}
	client := &http.Client{Timeout: o.Timeout}
	bw := bufio.NewWriter(w)
	defer bw.Flush()

	cands := Candidates(o.URL)
	active := o.URL
	n, fails := 0, 0
	tick := time.NewTicker(o.Interval)
	defer tick.Stop()
	for {
		body, code, err := fetch(ctx, client, active)
		if ctx.Err() != nil {
			return n, nil
		}
		if err == nil && code == http.StatusNotFound && active == o.URL {
			// try alternative locations once
			for _, c := range cands[1:] {
				b, cd, e := fetch(ctx, client, c)
				if e == nil && cd == http.StatusOK && json.Valid(b) {
					logf("URL %s returned 404, using %s", o.URL, c)
					active, body, code, err = c, b, cd, nil
					break
				}
			}
		}
		switch {
		case err != nil:
			fails++
			logf("poll failed (%d in a row): %v", fails, err)
		case code != http.StatusOK:
			fails++
			logf("poll failed (%d in a row): HTTP %d", fails, code)
		case !json.Valid(body):
			fails++
			logf("poll failed (%d in a row): invalid JSON", fails)
		default:
			fails = 0
			var buf bytes.Buffer
			if err := json.Compact(&buf, body); err != nil {
				break
			}
			line, _ := json.Marshal(Entry{T: time.Now().UnixMilli(), Body: buf.Bytes()})
			bw.Write(line)
			bw.WriteByte('\n')
			n++
			if n%60 == 0 {
				bw.Flush()
				logf("%d polls recorded", n)
			}
		}
		select {
		case <-ctx.Done():
			return n, nil
		case <-tick.C:
		}
	}
}

// Read parses an NDJSON recording. Malformed lines are returned as an error.
func Read(r io.Reader) ([]Entry, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 32<<20)
	var out []Entry
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return out, fmt.Errorf("line %d: %w", line, err)
		}
		if e.T == 0 || len(e.Body) == 0 {
			return out, fmt.Errorf("line %d: %w", line, errors.New("t or body missing"))
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// Summary describes a recording.
type Summary struct {
	Entries     int
	First, Last time.Time
	MaxAircraft int
	MaxWithPos  int
	Distinct    int
	SawGround   bool // at least one alt_baro == "ground"
}

// Summarize computes statistics, parsing only the fields it needs.
func Summarize(es []Entry) (Summary, error) {
	s := Summary{Entries: len(es)}
	seen := map[string]bool{}
	for i, e := range es {
		var doc struct {
			Aircraft []struct {
				Hex     string          `json:"hex"`
				Lat     *float64        `json:"lat"`
				AltBaro json.RawMessage `json:"alt_baro"`
			} `json:"aircraft"`
		}
		if err := json.Unmarshal(e.Body, &doc); err != nil {
			return s, fmt.Errorf("entry %d: %w", i, err)
		}
		t := time.UnixMilli(e.T)
		if i == 0 {
			s.First = t
		}
		s.Last = t
		withPos := 0
		for _, a := range doc.Aircraft {
			seen[a.Hex] = true
			if a.Lat != nil {
				withPos++
			}
			if string(a.AltBaro) == `"ground"` {
				s.SawGround = true
			}
		}
		if len(doc.Aircraft) > s.MaxAircraft {
			s.MaxAircraft = len(doc.Aircraft)
		}
		if withPos > s.MaxWithPos {
			s.MaxWithPos = withPos
		}
	}
	s.Distinct = len(seen)
	return s, nil
}

// ErrEnd is returned by a replay fetcher when the recording is exhausted.
var ErrEnd = errors.New("end of recording")

// NewReplayFetcher returns a function that yields the recorded bodies one by
// one (instead of querying the Pi) and ErrEnd afterwards.
func NewReplayFetcher(es []Entry) func(ctx context.Context) ([]byte, error) {
	i := 0
	return func(ctx context.Context) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i >= len(es) {
			return nil, ErrEnd
		}
		b := es[i].Body
		i++
		return b, nil
	}
}
