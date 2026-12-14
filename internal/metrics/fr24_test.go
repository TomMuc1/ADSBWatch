package metrics

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

const fr24Secret = "0123456789abcdef"

func fr24Body(status string) string {
	return `{"feed_status":"` + status + `","fr24key":"` + fr24Secret + `","local_ips":"192.168.1.10"}`
}

// newFR24 returns a Receiver whose feeder is the fake server's /monitor.json.
func newFR24(t *testing.T, f *fakeReceiver, addr *string) (*Receiver, *[]string) {
	t.Helper()
	r, logged := newTest(addr)
	u, err := url.Parse(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.fr24Port = u.Port()
	return r, logged
}

func fr24Light(r *Receiver, now time.Time) string {
	h := r.HostInfo(now)
	if h == nil {
		return ""
	}
	for _, s := range h.Services {
		if s.Name == "fr24" {
			return s.Status + " " + s.Message
		}
	}
	return ""
}

func TestFR24(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, logged := newFR24(t, f, &addr)
	now := t0
	step := func(d time.Duration, want string, hits int) {
		t.Helper()
		now = now.Add(d)
		r.Update(context.Background(), now)
		if got := fr24Light(r, now); got != want {
			t.Errorf("light %q, want %q", got, want)
		}
		if got := f.count("/monitor.json"); got != hits {
			t.Errorf("requests %d, want %d", got, hits)
		}
	}
	step(0, "", 1)              // never there
	step(30*time.Second, "", 1) // and then asked every minute only
	f.set("/monitor.json", fr24Body("connected"))
	step(30*time.Second, "green Connected", 2)
	step(10*time.Second, "green Connected", 2)
	f.set("/monitor.json", fr24Body("disconnected"))
	step(20*time.Second, "red Not connected", 3)
	f.set("/monitor.json", fr24Body("connected"))
	step(30*time.Second, "green Connected", 4)
	f.setCode("/monitor.json", http.StatusInternalServerError)
	step(30*time.Second, "green Connected", 5) // once is not enough
	step(30*time.Second, "red No answer", 6)
	f.setCode("/monitor.json", 0)
	step(30*time.Second, "green Connected", 7)
	f.set("/monitor.json", `{"fr24key":"`+fr24Secret+`"}`) // no feed_status
	step(30*time.Second, "green Connected", 8)
	f.set("/monitor.json", "not json "+fr24Secret)
	step(30*time.Second, "red No answer", 9)

	b, err := json.Marshal(r.HostInfo(now))
	if err != nil {
		t.Fatal(err)
	}
	all := string(b) + strings.Join(*logged, "\n")
	for _, never := range []string{fr24Secret, "192.168.1.10", "monitor.json"} {
		if strings.Contains(all, never) {
			t.Errorf("%q in the values or the log: %s", never, all)
		}
	}

	addr = f.srv.URL + "/other/aircraft.json" // a new address forgets the feeder
	if got := fr24Light(r, now); got != "" {
		t.Errorf("after a new address: %q", got)
	}
}

func TestFR24URL(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:8080/data/aircraft.json":           "http://192.168.1.10:8754/monitor.json",
		"https://user:pw@example.com/tar1090/data/a.json?x=1#f": "http://example.com:8754/monitor.json",
		"http://[fe80::1]:8080/data/aircraft.json":              "http://[fe80::1]:8754/monitor.json",
		"http://localhost/data/aircraft.json":                   "http://localhost:8754/monitor.json",
	} {
		if got, err := fr24URL(in, fr24DefaultPort); err != nil || got != want {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
}

func TestReceiverDecoderValues(t *testing.T) {
	stats := func(total, local string) string {
		return `{"total":{` + total + `},"last1min":{"start":1000,"end":1060,"local":{` + local + `}}}`
	}
	for _, c := range []struct {
		name, body    string
		uptime, share float64 // -1: none
	}{
		{"nothing lost", stats(`"start":100`, `"samples_processed":1000,"samples_dropped":0`), 960, 0},
		{"little", stats(`"start":100`, `"samples_processed":99999,"samples_dropped":1`), 960, 0.00001},
		{"much", stats(`"start":100`, `"samples_processed":75,"samples_dropped":25`), 960, 0.25},
		{"no samples", stats(`"start":100`, `"samples_processed":0,"samples_dropped":0`), 960, -1},
		{"fields missing", stats(`"start":100`, ``), 960, -1},
		{"restarted in the window", stats(`"start":1030`, `"samples_processed":75,"samples_dropped":25`), 30, -1},
		{"no decoder start", stats(``, `"samples_processed":75,"samples_dropped":25`), -1, 0.25},
	} {
		f := newFake(t)
		f.set("/data/stats.json", c.body)
		addr := f.srv.URL + "/data/aircraft.json"
		r, _ := newTest(&addr)
		r.Update(context.Background(), t0) // the receiver's clock is far off t0
		at := t0.Add(2 * time.Minute)
		h := r.HostInfo(at)
		if h == nil {
			h = &adsb.Host{}
		}
		check := func(what string, got *float64, want float64) {
			t.Helper()
			if (got == nil) != (want < 0) || got != nil && math.Abs(*got-want) > 1e-9 {
				if got == nil {
					t.Errorf("%s: %s missing, want %v", c.name, what, want)
				} else {
					t.Errorf("%s: %s %v, want %v", c.name, what, *got, want)
				}
			}
		}
		up := c.uptime
		if up >= 0 {
			up += 120
		}
		check("uptime", h.DecoderUptime, up)
		check("share", h.SamplesDropped, c.share)
		if h := r.HostInfo(t0.Add(statsMaxAge + time.Second)); h != nil {
			t.Errorf("%s: still there after %v: %+v", c.name, statsMaxAge, h)
		}
	}
}
