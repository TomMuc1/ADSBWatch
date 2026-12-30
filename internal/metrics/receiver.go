// Package metrics collects the values shown on the reception page.
package metrics

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/safe"
)

const (
	// SampleEvery is how often the service reads the values of this computer.
	SampleEvery = 5 * time.Second
	// minStatsWindow is the shortest statistics window taken, in seconds.
	minStatsWindow = 30.0

	// stats.json is fetched once per clock minute, in its second half, so that
	// every minute record gets exactly one set of statistics.
	statsSecond = 30
	// Without new statistics the request is repeated with every check up to here. The
	// rest of the minute is left for the answer to arrive and be taken.
	statsLastSecond = 50

	receiverEvery = time.Minute // the receiver may be switched by hand
	retryEvery    = time.Minute // status.json after a failure
	checkEvery    = 5 * time.Second
	fetchTimeout  = 5 * time.Second
	maxBody       = 1 << 20

	statsFile    = "stats.json"
	receiverFile = "receiver.json"
	statusFile   = "status.json"

	// The values of status.json count only while the file is being renewed.
	hostMaxAge = 30 * time.Second
	// The decoder uptime and lost samples shown on the status page.
	statsMaxAge = 3 * time.Minute

	// Where PiAware writes status.json on its own computer.
	piawareStatusPath = "/run/piaware/status.json"
)

// Receiver fetches stats.json and receiver.json from next to the aircraft.json
// in use, status.json (PiAware) from the root of the same server and the status of
// Flightradar24's feeder from its port on the same device (fr24.go). If that
// server is this computer and PiAware's own status.json is fresh, the file is read
// instead of asking the server. All files are optional. Everything is forgotten when the address changes. The location
// is kept in memory only and never logged.
type Receiver struct {
	Logf func(format string, args ...interface{}) // default log.Printf
	// OnFile, if set, gets every file taken over, by its source name ("stats", "receiver",
	// "status") and the time of the request: new windows of stats.json, receiver.json ("{}"
	// when there is none) and status.json. It is called with the lock of the Receiver held
	// and must not call back into it. For the counter of the core v2 (figures/count).
	OnFile func(src string, body []byte, at time.Time)

	aircraftURL func() string
	client      *http.Client
	statusPath  string                 // PiAware's status.json on this computer
	isLocal     func(host string) bool // whether a host name or address is this computer
	wake        chan struct{}

	mu           sync.Mutex
	base         string    // aircraft.json URL the values below belong to
	statsAt      time.Time // request that settled its minute (new statistics, or no such file)
	statsAsked   bool      // whether stats.json was requested at all
	missAt       time.Time // last request that brought nothing new; zero if none
	missWhy      string    // its reason
	missing      bool      // the minutes without statistics have been logged
	nextReceiver schedule
	pending      *adsb.Stats // not yet taken
	lastEnd      float64     // end of the newest statistics window seen
	lat, lon     *float64
	decoder      string // named by receiver.json
	nextStatus   schedule
	host         adsb.Host       // last status.json
	hostTime     *float64        // last time stamp seen in it
	hostChanged  time.Time       // request that last saw it change; zero if never
	reported     map[string]bool // files whose failure has been logged

	// From the newest complete window of stats.json, valid for statsMaxAge after its request.
	decoderAt      time.Time
	decoderUptime  *float64 // seconds at decoderAt, by the receiver's clock
	samplesDropped *float64 // share, 0 to 1

	fr24Port string
	fr24     fr24State
}

// statsDue reports whether stats.json is to be fetched at now; last is the request
// that settled its minute, zero if there was none.
func statsDue(last, now time.Time) bool {
	return now.Second() >= statsSecond && now.Second() <= statsLastSecond && !now.Truncate(time.Minute).Equal(last.Truncate(time.Minute))
}

// schedule says when a file is due again.
type schedule struct {
	at   time.Time // last attempt
	wait time.Duration
}

func (s schedule) due(now time.Time) bool {
	return s.at.IsZero() || now.Sub(s.at) >= s.wait || now.Before(s.at) // clock set back
}

// NewReceiver creates a Receiver. aircraftURL returns the aircraft.json URL
// currently in use, "" if there is none (replay).
func NewReceiver(aircraftURL func() string) *Receiver {
	return &Receiver{Logf: log.Printf, aircraftURL: aircraftURL, client: ownreceiver.NewClient(),
		statusPath: piawareStatusPath, isLocal: ownreceiver.IsLocalHost, reported: map[string]bool{},
		fr24Port: fr24DefaultPort, wake: make(chan struct{}, 1)}
}

// Run keeps the values up to date until ctx is cancelled.
func (r *Receiver) Run(ctx context.Context) {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		safe.Do("receiver statistics", func() { r.Update(ctx, time.Now()) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.wake:
		}
	}
}

// Refresh fetches receiver.json again at once and forgets the values of the decoder: another
// one may run at the same address now.
func (r *Receiver) Refresh() {
	r.mu.Lock()
	r.nextReceiver = schedule{}
	r.decoderAt, r.decoderUptime, r.samplesDropped = time.Time{}, nil, nil
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Update fetches the files that are due at now.
func (r *Receiver) Update(ctx context.Context, now time.Time) {
	r.mu.Lock()
	r.sync()
	base := r.base
	if !r.missAt.IsZero() && !r.missAt.Truncate(time.Minute).Equal(now.Truncate(time.Minute)) {
		if !r.missing { // once, until there are statistics again
			r.Logf("receiver: a minute without statistics: %s", r.missWhy)
		}
		r.missing, r.missAt = true, time.Time{}
	}
	wantStats := base != "" && (!r.statsAsked || statsDue(r.statsAt, now))
	wantReceiver := base != "" && r.nextReceiver.due(now)
	wantStatus := base != "" && r.nextStatus.due(now)
	wantFR24 := base != "" && r.fr24.next.due(now)
	r.mu.Unlock()
	if wantReceiver {
		r.updateReceiver(ctx, base, now)
	}
	if wantStats {
		r.updateStats(ctx, base, now)
	}
	if wantStatus {
		r.updateStatus(ctx, base, now)
	}
	if wantFR24 {
		r.updateFR24(ctx, base, now)
	}
}

// Host returns temperature (°C) and CPU load (percent) of the receiver's device
// from status.json; each may be nil. There are none until the time stamp of the
// file has changed once, nor when its last change is older than hostMaxAge. Only
// the times of the requests count, not the receiver's clock.
func (r *Receiver) Host(now time.Time) (temp, cpu *float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hostValid(now) {
		return nil, nil
	}
	return r.host.Temp, r.host.CPU
}

// HostInfo returns what is known about the receiver's device: status lights,
// versions, uptime, temperature and load from status.json (under the same
// conditions as Host), the light of Flightradar24's feeder, the decoder
// named by receiver.json, and from stats.json the uptime of the decoder and the share of lost radio samples. It is nil when
// there is nothing of all this.
func (r *Receiver) HostInfo(now time.Time) *adsb.Host {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sync()
	out := &adsb.Host{}
	if r.hostValid(now) {
		h := r.host
		out.Services = append(out.Services, h.Services...)
		out.PiAwareVersion, out.Dump1090Version, out.Uptime = h.PiAwareVersion, h.Dump1090Version, h.Uptime
		out.Temp, out.CPU = h.Temp, h.CPU
	}
	out.Decoder = r.decoder
	if s := r.fr24.service(); s != nil {
		out.Services = append(out.Services, *s)
	}
	if age := now.Sub(r.decoderAt); !r.decoderAt.IsZero() && age <= statsMaxAge && age >= -statsMaxAge {
		if r.decoderUptime != nil {
			up := *r.decoderUptime
			if age > 0 {
				up += age.Seconds()
			}
			out.DecoderUptime = &up
		}
		out.SamplesDropped = r.samplesDropped
	}
	if len(out.Services) == 0 && out.Decoder == "" && out.PiAwareVersion == "" && out.Dump1090Version == "" && out.Uptime == nil &&
		out.Temp == nil && out.CPU == nil && out.DecoderUptime == nil && out.SamplesDropped == nil {
		return nil
	}
	return out
}

// noteDecoder keeps the values of a new complete window that are only shown as
// they are now. r.mu must be held.
func (r *Receiver) noteDecoder(s *adsb.Stats, now time.Time) {
	r.decoderAt, r.decoderUptime, r.samplesDropped = now, nil, nil
	if s.DecoderStart != nil && *s.End >= *s.DecoderStart {
		up := *s.End - *s.DecoderStart // both by the receiver's clock
		r.decoderUptime = &up
	}
	if p, d := s.SamplesProcessed, s.SamplesDropped; !s.Restarted() && p != nil && d != nil && *p >= 0 && *d >= 0 && *p+*d > 0 {
		share := *d / (*p + *d)
		r.samplesDropped = &share
	}
}

// hostValid reports whether the values of status.json count at now. r.mu must be held.
func (r *Receiver) hostValid(now time.Time) bool {
	r.sync()
	if r.host.Time == nil || r.hostChanged.IsZero() {
		return false
	}
	// now may be slightly older than a request that ran meanwhile.
	age := now.Sub(r.hostChanged)
	return age <= hostMaxAge && age >= -hostMaxAge
}

// TakeStats returns the statistics that arrived since the last call, or nil.
// A window is returned only once, identified by its end.
func (r *Receiver) TakeStats() *adsb.Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sync()
	s := r.pending
	r.pending = nil
	return s
}

// Location returns the antenna location from receiver.json, if it has one.
func (r *Receiver) Location() (lat, lon float64, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sync()
	if r.lat == nil || r.lon == nil {
		return 0, 0, false
	}
	return *r.lat, *r.lon, true
}

// sync forgets everything if the address has changed. r.mu must be held.
func (r *Receiver) sync() {
	u := r.aircraftURL()
	if u == r.base {
		return
	}
	r.base = u
	r.statsAt, r.nextReceiver = time.Time{}, schedule{}
	r.statsAsked, r.missAt, r.missing = false, time.Time{}, false
	r.pending, r.lastEnd, r.lat, r.lon, r.decoder = nil, 0, nil, nil, ""
	r.nextStatus, r.host, r.hostTime, r.hostChanged = schedule{}, adsb.Host{}, nil, time.Time{}
	r.reported = map[string]bool{}
	r.decoderAt, r.decoderUptime, r.samplesDropped = time.Time{}, nil, nil
	r.fr24 = fr24State{}
}

// current reports whether base is still the address in use. r.mu must be held.
func (r *Receiver) current(base string) bool {
	r.sync()
	return r.base == base
}

func (r *Receiver) updateStats(ctx context.Context, base string, now time.Time) {
	body, code, err := r.fetchSibling(ctx, base, statsFile)
	var s *adsb.Stats
	if err == nil {
		s, err = adsb.ParseStats(body)
	}
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.current(base) {
		return
	}
	r.statsAsked = true
	r.report(statsFile, err)
	why := ""
	switch {
	case code == http.StatusNotFound:
		r.statsAt, r.missAt = now, time.Time{} // there is no such file: ask once per minute
		return
	case err != nil:
		r.missAt = time.Time{} // logged above
		return
	case s.End == nil:
		why = "the window has no end"
	case *s.End == r.lastEnd:
		why = "the file was not renewed"
	case s.Window() < minStatsWindow:
		why = fmt.Sprintf("the window is too short (%.0f s)", s.Window())
	default:
		r.statsAt, r.missAt, r.missing = now, time.Time{}, false
		r.pending, r.lastEnd = s, *s.End
		r.noteDecoder(s, now)
		r.onFile("stats", body, now)
		return
	}
	if now.Second() >= statsSecond { // before, it was only the first request after the start
		r.missAt, r.missWhy = now, why
	}
}

func (r *Receiver) updateReceiver(ctx context.Context, base string, now time.Time) {
	body, code, err := r.fetchSibling(ctx, base, receiverFile)
	var rc *adsb.Receiver
	if err == nil {
		rc, err = adsb.ParseReceiver(body)
	}
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.current(base) {
		return
	}
	r.nextReceiver = schedule{now, receiverEvery}
	r.report(receiverFile, err)
	switch {
	case err == nil:
		r.lat, r.lon, r.decoder = rc.Lat, rc.Lon, rc.Decoder
		r.onFile("receiver", body, now)
	case code == http.StatusNotFound:
		r.lat, r.lon, r.decoder = nil, nil, ""
		r.onFile("receiver", []byte("{}"), now)
	} // after another failure the values are kept
}

func (r *Receiver) updateStatus(ctx context.Context, base string, now time.Time) {
	body, ok := r.localStatus(base, now)
	var err error
	if !ok {
		var u string
		u, err = rootURL(base, statusFile)
		if err == nil {
			body, _, err = r.get(ctx, u)
		}
	}
	var h *adsb.Host
	if err == nil {
		h, err = adsb.ParseHost(body)
	}
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.current(base) {
		return
	}
	r.report(statusFile, err)
	r.nextStatus = schedule{at: now} // again with the next check
	if err != nil {
		r.nextStatus.wait = retryEvery
		return
	}
	r.host = *h
	r.onFile("status", body, now)
	if h.Time != nil {
		if r.hostTime != nil && *r.hostTime != *h.Time {
			r.hostChanged = now
		}
		r.hostTime = h.Time
	}
}

// localStatus reads PiAware's status.json from this computer when base points
// to it and the file was changed within hostMaxAge of now.
func (r *Receiver) localStatus(base string, now time.Time) ([]byte, bool) {
	u, err := url.Parse(base)
	if err != nil || r.statusPath == "" || !r.isLocal(u.Hostname()) {
		return nil, false
	}
	f, err := os.Open(r.statusPath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	if age := now.Sub(fi.ModTime()); age > hostMaxAge || age < -hostMaxAge {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBody+1))
	if err != nil || len(b) > maxBody {
		return nil, false
	}
	return b, true
}

func (r *Receiver) onFile(src string, body []byte, at time.Time) {
	if r.OnFile != nil {
		r.OnFile(src, body, at)
	}
}

// report logs a failing file once, until it has worked again. r.mu must be held.
func (r *Receiver) report(file string, err error) {
	if err == nil {
		r.reported[file] = false
		return
	}
	if !r.reported[file] {
		r.reported[file] = true
		r.Logf("receiver: %s not available: %v", file, err)
	}
}

// siblingURL replaces the file name of the aircraft.json URL.
func siblingURL(aircraft, file string) (string, error) {
	return withPath(aircraft, func(p string) string {
		if dir, _ := path.Split(p); dir != "" {
			return dir + file
		}
		return "/" + file
	})
}

// rootURL is the address of file at the root of the aircraft.json server.
func rootURL(aircraft, file string) (string, error) {
	return withPath(aircraft, func(string) string { return "/" + file })
}

func withPath(aircraft string, change func(string) string) (string, error) {
	u, err := url.Parse(aircraft)
	if err != nil {
		return "", err
	}
	u.Path, u.RawPath = change(u.Path), ""
	return u.String(), nil
}

func (r *Receiver) fetchSibling(ctx context.Context, base, file string) ([]byte, int, error) {
	u, err := siblingURL(base, file)
	if err != nil {
		return nil, 0, err
	}
	return r.get(ctx, u)
}

func (r *Receiver) get(ctx context.Context, u string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err == nil && len(b) > maxBody {
		err = fmt.Errorf("response larger than %d bytes from %s", maxBody, u)
	}
	return b, resp.StatusCode, err
}
