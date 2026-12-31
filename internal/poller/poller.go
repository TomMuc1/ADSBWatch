// Package poller fetches aircraft.json on a fixed beat of one interval by its own
// clock, never overlapping, with backoff on errors and a simple online/offline status (SPEC section 2/3).
package poller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/record"
)

// Fetcher returns the raw aircraft.json body. record.ErrEnd stops the poller.
type Fetcher func(ctx context.Context) ([]byte, error)

// Handler receives each new parsed snapshot with the server receive time; the same file read again is not new.
type Handler func(s *adsb.Snapshot, recv time.Time)

// Status is a point-in-time copy of the poller state.
type Status struct {
	Online       bool      // last fetch succeeded
	OfflineSince time.Time // zero while online (or before the first attempt)
	LastOK       time.Time
	BackSince    time.Time // when data came again after the last outage (outageAfter); zero without one
	LastError    string    // why it is offline, packed (i18n.Pack)
	URL          string    // currently used URL (HTTP fetcher only)
	Source       string    // detected decoder (adsb.Source…); "" before the first data
	MsgPerSec    float64   // receiver message rate
	RateKnown    bool      // MsgPerSec has been measured; it takes two answers of the same address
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
	// Exact, if set, reports whether the address must be kept although it answers 404: it was
	// chosen for a receiver that is just restarting. nil = never.
	Exact func() bool
	// Moved, if set, is called when another address than the one set is used or no longer used: its receiver
	// may count differently.
	Moved func()

	fetch   Fetcher
	handler Handler
	urlFn   func() string
	setURL  func(string)
	http    *httpFetcher // nil without an address

	mu       sync.Mutex
	st       Status
	fails    int
	lastMsgs int64
	lastNow  float64
	newAt    time.Time // when its time had changed last
	urlGen   int       // counts address changes
}

// New creates a Poller.
func New(f Fetcher, h Handler) *Poller {
	return &Poller{Interval: time.Second, Timeout: 2 * time.Second, MaxBackoff: 10 * time.Second,
		Now: time.Now, fetch: f, handler: h}
}

// NewHTTP creates a Poller for a URL, with the 404 fallbacks from SPEC 3.
func NewHTTP(url string, h Handler) *Poller {
	hf := &httpFetcher{cands: record.Candidates(url), client: ownreceiver.NewClient()}
	hf.active = url
	p := New(hf.fetch, h)
	p.http, p.urlFn = hf, hf.url
	p.setURL = hf.setURL
	hf.exact = func() bool { return p.Exact != nil && p.Exact() }
	hf.moved = func() {
		p.mu.Lock()
		p.forget()
		p.mu.Unlock()
		if p.Moved != nil {
			p.Moved()
		}
	}
	return p
}

type httpFetcher struct {
	client *http.Client
	cands  []string
	exact  func() bool
	moved  func()

	mu     sync.Mutex
	active string
	tried  time.Time // when the fallbacks of the current URL were searched last
	lost   time.Time // since when the fallback in use has not delivered, zero while it does
	// stood are the times of the receiver in the old files that were given up: still the same, they are not taken again.
	stood map[float64]bool
}

const (
	searchEvery = time.Minute      // between two searches for a fallback
	giveUpAfter = 10 * time.Second // a fallback that does not deliver for less is kept
)

// setURL switches to a new URL and re-enables the 404 fallback search.
func (h *httpFetcher) setURL(u string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cands = record.Candidates(u)
	h.active = u
	h.tried, h.lost, h.stood = time.Time{}, time.Time{}, nil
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
	h.mu.Lock()
	u, cands := h.active, h.cands
	search := time.Since(h.tried) >= searchEvery
	h.mu.Unlock()
	b, code, err := h.get(ctx, u)
	if err == nil && code == http.StatusOK {
		return b, nil
	}
	if u == cands[0] && err == nil && code == http.StatusNotFound && search && !h.exact() {
		h.mu.Lock()
		h.tried = time.Now()
		h.mu.Unlock()
		for _, c := range cands[1:] {
			if b2, c2, e2 := h.get(ctx, c); e2 == nil && c2 == http.StatusOK && h.usable(b2) {
				if h.use(u, c, time.Now()) {
					log.Printf("poller: %s returned 404, using %s", u, c)
				}
				return b2, nil
			}
		}
	}
	return nil, explain(u, code, err)
}

// usable reports whether the answer of a fallback is aircraft data, and not an old file that was given up.
func (h *httpFetcher) usable(b []byte) bool {
	s, err := adsb.Parse(b)
	if err != nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.stood[s.Now]
}

// delivered notes whether the address in use has answered with aircraft data. A fallback that has not for
// giveUpAfter is given up.
func (h *httpFetcher) delivered(ok bool) {
	h.mu.Lock()
	if ok || h.active == h.cands[0] {
		h.lost = time.Time{}
	} else if h.lost.IsZero() {
		h.lost = time.Now()
	}
	gone := !h.lost.IsZero() && time.Since(h.lost) >= giveUpAfter
	h.mu.Unlock()
	if gone {
		h.giveUp()
	}
}

// standsStill gives up a fallback that goes on serving the old file with the receiver time now.
func (h *httpFetcher) standsStill(now float64) {
	h.mu.Lock()
	if h.active != h.cands[0] {
		if h.stood == nil {
			h.stood = map[float64]bool{}
		}
		h.stood[now] = true
	}
	h.mu.Unlock()
	h.giveUp()
}

// giveUp leaves a fallback that does not deliver any more: the address of the settings again, from the next
// poll on.
func (h *httpFetcher) giveUp() {
	h.mu.Lock()
	u, set := h.active, h.cands[0]
	h.mu.Unlock()
	if u != set && h.use(u, set, time.Time{}) {
		log.Printf("poller: %s does not deliver, using %s again", u, set)
	}
}

// use changes the address from old to u, unless another one was set meanwhile.
func (h *httpFetcher) use(old, u string, tried time.Time) bool {
	h.mu.Lock()
	ok := h.active == old
	if ok {
		h.active, h.tried, h.lost = u, tried, time.Time{}
	}
	h.mu.Unlock()
	if ok {
		h.moved()
	}
	return ok
}

// explain says in the language of the user why there is no data, with the technical message behind.
func explain(u string, code int, err error) error {
	var dns *net.DNSError
	var wait net.Error
	switch {
	case err == nil && code == http.StatusNotFound:
		return i18n.E("err.receiver.not_found", "error", fmt.Sprintf("HTTP %d, %s", code, u))
	case err == nil:
		return i18n.E("err.receiver.answer", "error", fmt.Sprintf("HTTP %d, %s", code, u))
	case errors.As(err, &dns):
		return i18n.E("err.receiver.name", "error", err.Error())
	case errors.Is(err, syscall.ECONNREFUSED):
		return i18n.E("err.receiver.refused", "error", err.Error())
	case errors.As(err, &wait) && wait.Timeout() || errors.Is(err, context.DeadlineExceeded):
		return i18n.E("err.receiver.timeout", "error", err.Error())
	}
	return i18n.E("err.receiver.unreachable", "error", err.Error())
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
		p.urlGen++
		p.forget()
		p.mu.Unlock()
	}
}

// forget drops what belongs to the receiver of the address before: another one counts differently, and its
// software is detected again with the next data. Called with mu held.
func (p *Poller) forget() {
	p.st.Source, p.lastNow, p.newAt = "", 0, time.Time{}
	p.lastMsgs, p.st.MsgPerSec, p.st.RateKnown = 0, 0, false
}

// outageAfter is how long no data must have come for an outage; a fetch that fails now and then is none.
const outageAfter = 10 * time.Second

// StaleAfter is how long the time of the receiver may stand still before it counts as offline.
const StaleAfter = 30 * time.Second

// stale reports whether the answers have not been new for StaleAfter, and since when. Called with mu held.
func (p *Poller) stale(now float64, recv time.Time) (since time.Time, old bool) {
	if now <= 0 {
		return since, false // no time in the answer
	}
	if now != p.lastNow || p.newAt.IsZero() || recv.Before(p.newAt) {
		p.newAt = recv
		return since, false
	}
	return p.newAt, recv.Sub(p.newAt) >= StaleAfter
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
	next := time.Now()
	for {
		end := p.iteration(ctx)
		if end || ctx.Err() != nil {
			return ctx.Err()
		}
		next = p.nextBeat(next, time.Now())
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// nextBeat returns the next poll time. After an error the backoff counts from now and
// starts a new beat; otherwise it is the next point of the beat start + n x interval
// after now: beats missed while a request ran are skipped, not made up.
func (p *Poller) nextBeat(prev, now time.Time) time.Time {
	p.mu.Lock()
	failing := p.fails > 0
	iv := p.Interval
	p.mu.Unlock()
	if failing {
		return now.Add(p.delay())
	}
	next := prev.Add(iv)
	if !next.After(now) && iv > 0 {
		next = next.Add((now.Sub(next)/iv + 1) * iv)
	}
	return next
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
		if snap, err = adsb.Parse(body); err == adsb.ErrNoAircraft {
			err = i18n.E("err.receiver.other")
		} else if err != nil {
			err = i18n.E("err.receiver.format", "error", err.Error())
		}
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
	if gen != p.urlGen { // the address has changed meanwhile: this belongs to the receiver before
		p.mu.Unlock()
		return false
	}
	p.st.Polls++
	since, stale := recv, false
	if err == nil {
		if from, old := p.stale(snap.Now, recv); old {
			since, err = from, i18n.E("err.receiver.stale")
			stale = true
		}
	}
	if err != nil {
		p.fails++
		p.st.Failures++
		p.st.Online = false
		p.st.LastError = i18n.Pack(err)
		if p.st.OfflineSince.IsZero() {
			p.st.OfflineSince = since
		}
		p.mu.Unlock()
		if p.http != nil && stale {
			p.http.standsStill(snap.Now)
		} else if p.http != nil {
			p.http.delivered(false)
		}
		return false
	}
	p.fails = 0
	// readsb stays detected until the address changes: without its database a single
	// document may lack every readsb-only key.
	if p.st.Source != adsb.SourceReadsb {
		p.st.Source = source
	}
	if !p.st.OfflineSince.IsZero() && recv.Sub(p.st.OfflineSince) >= outageAfter {
		p.st.BackSince = recv
	}
	p.st.Online, p.st.OfflineSince, p.st.LastError, p.st.LastOK = true, time.Time{}, "", recv
	again := snap.Now > 0 && snap.Now == p.lastNow
	if snap.Now > 0 {
		p.st.ClockSkew = time.Duration((snap.Now - float64(recv.UnixNano())/1e9) * float64(time.Second))
		if dn := snap.Now - p.lastNow; p.lastNow > 0 && dn > 0 && snap.Messages >= p.lastMsgs {
			p.st.RateKnown = true
			p.st.MsgPerSec = float64(snap.Messages-p.lastMsgs) / dn
		}
		p.lastNow, p.lastMsgs = snap.Now, snap.Messages
	}
	p.mu.Unlock()
	if p.http != nil {
		p.http.delivered(true)
	}
	if p.handler != nil && !again {
		p.handler(snap, recv)
	}
	return false
}
