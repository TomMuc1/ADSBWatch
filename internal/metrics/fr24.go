package metrics

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"time"

	"adsbwatch/internal/adsb"
)

// Flightradar24's feeder (fr24feed) reports its state in monitor.json. The file
// also holds the sharing key of the user and addresses: only feed_status is read,
// and neither the body nor an error of this request is ever stored or logged.
const (
	fr24DefaultPort = "8754"
	fr24File        = "monitor.json"
	fr24Every       = 30 * time.Second
	fr24Unseen      = time.Minute // while it has never answered
	fr24Timeout     = 2 * time.Second
	fr24Failures    = 2 // in a row until "No answer"
)

type fr24State struct {
	next      schedule
	seen      bool // it has answered since the address was set
	connected bool // in its last answer
	fails     int  // in a row
}

// service is the status light, nil as long as the feeder has never answered.
func (f fr24State) service() *adsb.Service {
	if !f.seen {
		return nil
	}
	s := &adsb.Service{Name: "fr24", Status: "red", Message: "Not connected"}
	switch {
	case f.fails >= fr24Failures:
		s.Message = "No answer"
	case f.connected:
		s.Status, s.Message = "green", "Connected"
	}
	return s
}

// fr24URL is the address of monitor.json on the device of the aircraft.json URL.
func fr24URL(aircraft, port string) (string, error) {
	u, err := url.Parse(aircraft)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if host == "" { // a file of this computer
		host = "localhost"
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/" + fr24File}).String(), nil
}

// fr24Status asks the feeder; ok is false without a usable answer.
func (r *Receiver) fr24Status(ctx context.Context, base string) (status string, ok bool) {
	u, err := fr24URL(base, r.fr24Port)
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, fr24Timeout)
	defer cancel()
	body, _, err := r.get(ctx, u)
	if err != nil {
		return "", false
	}
	var doc struct {
		FeedStatus *string `json:"feed_status"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.FeedStatus == nil {
		return "", false
	}
	return *doc.FeedStatus, true
}

func (r *Receiver) updateFR24(ctx context.Context, base string, now time.Time) {
	status, ok := r.fr24Status(ctx, base)
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.current(base) {
		return
	}
	f := &r.fr24
	if ok {
		f.seen, f.connected, f.fails = true, status == "connected", 0
	} else if f.fails < fr24Failures {
		f.fails++
	}
	f.next = schedule{at: now, wait: fr24Every}
	if !f.seen {
		f.next.wait = fr24Unseen
	}
}
