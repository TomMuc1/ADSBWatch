// Package poller fetches aircraft.json once per interval, never overlapping,
// with backoff on errors and a simple online/offline status (SPEC section 2/3).
package poller

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/record"
)

// Fetcher returns the raw aircraft.json body. record.ErrEnd stops the poller.
type Fetcher func(ctx context.Context) ([]byte, error)

// Handler receives each successfully parsed snapshot with the server receive time.
type Handler func(s *adsb.Snapshot, recv time.Time)

// Status is a point-in-time copy of the poller state.
type Status struct {
	Online       bool      // last fetch succeeded
	OfflineSince time.Time // zero while online (or before the first attempt)
	LastOK       time.Time
	LastError    string
	URL          string  // currently used URL (HTTP fetcher only)
	Source       string  // detected decoder (adsb.Source…); "" before the first data
	MsgPerSec    float64 // receiver message rate
	RateKnown    bool    // MsgPerSec has been measured; it takes two answers of the same address
	Polls        int64
	Failures     int64
	ClockSkew    time.Duration // receiver "now" minus server time at last success
}

// Poller runs the fetch loop. Create with New; fields may be set before Run.
type Poller struct {
	Interval   time.Duration    // default 1s
	Timeout    time.Duration    // per request, default 2s
	MaxBackoff time.Duration    // default 10s
	Now        func() time.Time // injectable clock for tests

	fetch   Fetcher
	handler Handler
	urlFn   func() string
	setURL  func(string)

	mu       sync.Mutex
	st       Status
	fails    int
	lastMsgs int64
	lastNow  float64
	urlGen   int // counts address changes
}

// New creates a Poller.
func New(f Fetcher, h Handler) *Poller {
	return &Poller{Interval: time.Second, Timeout: 2 * time.Second, MaxBackoff: 10 * time.Second,
		Now: time.Now, fetch: f, handler: h}
}

// NewHTTP creates a Poller for a URL, with the 404 fallbacks from SPEC 3.
func NewHTTP(url string, h Handler) *Poller {
	hf := &httpFetcher{cands: record.Candidates(url), client: &http.Client{}}
	hf.active = url
	p := New(hf.fetch, h)
	p.urlFn = hf.url
	p.setURL = hf.setURL
	return p
}

type httpFetcher struct {
	client *http.Client
	cands  []string

	mu     sync.Mutex
	active string
	tried  bool // fallbacks already searched for the current URL
}

// setURL switches to a new URL and re-enables the 404 fallback search.
func (h *httpFetcher) setURL(u string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cands = record.Candidates(u)
	h.active = u
	h.tried = false
}

func (h *httpFetcher) url() string { h.mu.Lock(); defer h.mu.Unlock(); return h.active }

func (h *httpFetcher) get(ctx context.Context, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return b, resp.StatusCode, err
}

func (h *httpFetcher) fetch(ctx context.Context) ([]byte, error) {
	u := h.url()
	b, code, err := h.get(ctx, u)
	if err == nil && code == http.StatusNotFound && !h.tried {
		h.mu.Lock()
		h.tried = true
		h.mu.Unlock()
		for _, c := range h.cands[1:] {
			if b2, c2, e2 := h.get(ctx, c); e2 == nil && c2 == http.StatusOK {
				h.mu.Lock()
				h.active = c
				h.mu.Unlock()
				log.Printf("poller: %s returned 404, using %s", u, c)
				return b2, nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", code, u)
	}
	return b, nil
}

// SetInterval changes the poll interval; it applies from the next cycle.
func (p *Poller) SetInterval(d time.Duration) {
	p.mu.Lock()
	p.Interval = d
	p.mu.Unlock()
}

// SetURL changes the receiver URL (HTTP pollers only; otherwise a no-op).
func (p *Poller) SetURL(u string) {
	if p.setURL != nil {
		p.setURL(u)
		p.mu.Lock()
		p.st.Source = "" // detected again with the next data
		p.urlGen++
		p.lastNow, p.lastMsgs, p.st.MsgPerSec, p.st.RateKnown = 0, 0, 0, false // another receiver counts differently
		p.mu.Unlock()
	}
}

// Status returns a copy of the current status.
func (p *Poller) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.st
	if p.urlFn != nil {
		s.URL = p.urlFn()
	}
	return s
}

// Run polls until ctx is cancelled or the fetcher returns record.ErrEnd.
// A panic inside one iteration is logged and does not end the loop.
func (p *Poller) Run(ctx context.Context) error {
	for {
		end := p.iteration(ctx)
		if end || ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.delay()):
		}
	}
}

func (p *Poller) delay() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.Interval
	for i := 0; i < p.fails && d < p.MaxBackoff; i++ {
		d *= 2
	}
	if d > p.MaxBackoff && p.fails > 0 {
		d = p.MaxBackoff
	}
	return d
}

// isTar1090 reports whether the path of an aircraft.json URL belongs to tar1090.
func isTar1090(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.Contains(u.Path, "tar1090")
}

// iteration performs one poll; returns true if the data source is exhausted.
func (p *Poller) iteration(ctx context.Context) (end bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic: %v\n%s", r, debug.Stack())
		}
	}()
	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	p.mu.Lock()
	gen := p.urlGen
	p.mu.Unlock()
	body, err := p.fetch(rctx)
	if err == record.ErrEnd {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	var snap *adsb.Snapshot
	if err == nil {
		snap, err = adsb.Parse(body)
	}
	source := ""
	if err == nil {
		source = snap.Source
		if p.urlFn != nil && isTar1090(p.urlFn()) {
			source = adsb.SourceReadsb // tar1090 is the readsb web interface
		}
	}
	recv := p.Now()
	p.mu.Lock()
	p.st.Polls++
	if err != nil {
		p.fails++
		p.st.Failures++
		p.st.Online = false
		p.st.LastError = err.Error()
		if p.st.OfflineSince.IsZero() {
			p.st.OfflineSince = recv
		}
		p.mu.Unlock()
		return false
	}
	p.fails = 0
	// readsb stays detected until the address changes: without its database a single
	// document may lack every readsb-only key. Data of an old address does not count.
	if gen == p.urlGen && p.st.Source != adsb.SourceReadsb {
		p.st.Source = source
	}
	p.st.Online, p.st.OfflineSince, p.st.LastError, p.st.LastOK = true, time.Time{}, "", recv
	if snap.Now > 0 {
		p.st.ClockSkew = time.Duration((snap.Now - float64(recv.UnixNano())/1e9) * float64(time.Second))
		if dn := snap.Now - p.lastNow; gen == p.urlGen && p.lastNow > 0 && dn > 0 && snap.Messages >= p.lastMsgs {
			p.st.RateKnown = true
			p.st.MsgPerSec = float64(snap.Messages-p.lastMsgs) / dn
		}
		if gen == p.urlGen {
			p.lastNow, p.lastMsgs = snap.Now, snap.Messages
		}
	}
	p.mu.Unlock()
	if p.handler != nil {
		p.handler(snap, recv)
	}
	return false
}
