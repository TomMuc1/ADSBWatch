package metrics

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

// fakeReceiver serves the given paths and counts all requests.
type fakeReceiver struct {
	mu    sync.Mutex
	files map[string]string // path -> body
	code  map[string]int    // path -> status other than 200 / 404
	hits  map[string]int
	srv   *httptest.Server
}

func newFake(t *testing.T) *fakeReceiver {
	f := &fakeReceiver{files: map[string]string{}, code: map[string]int{}, hits: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hits[q.URL.Path]++
		if c := f.code[q.URL.Path]; c != 0 {
			w.WriteHeader(c)
			return
		}
		body, ok := f.files[q.URL.Path]
		if !ok {
			http.NotFound(w, q)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeReceiver) set(path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = body
}

func (f *fakeReceiver) setCode(path string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.code[path] = code
}

func (f *fakeReceiver) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func testdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// files keeps what a Receiver hands on (OnFile): the newest statistics not looked at yet and the last receiver.json.
type files struct {
	stats *adsb.Stats
	place *adsb.Receiver
}

var taken = map[*Receiver]*files{}

func takeStats(r *Receiver) *adsb.Stats {
	s := taken[r].stats
	taken[r].stats = nil
	return s
}

func located(r *Receiver) bool { p := taken[r].place; return p != nil && p.Lat != nil && p.Lon != nil }

// host is temperature and load as HostInfo shows them.
func host(r *Receiver, now time.Time) (temp, cpu *float64) {
	if h := r.HostInfo(now); h != nil {
		return h.Temp, h.CPU
	}
	return nil, nil
}

func newTest(addr *string) (*Receiver, *[]string) {
	r := NewReceiver(func() string { return *addr })
	r.statusPath = "" // never this computer's file, unless a test sets it
	r.fr24Port = "1"  // never a feeder on this computer, unless a test sets it
	f := &files{}
	taken[r] = f
	r.OnFile = func(src string, body []byte, _ time.Time) {
		switch src {
		case "stats":
			f.stats, _ = adsb.ParseStats(body)
		case "receiver":
			f.place, _ = adsb.ParseReceiver(body)
		}
	}
	var logged []string
	r.Logf = func(format string, a ...interface{}) { logged = append(logged, fmt.Sprintf(format, a...)) }
	return r, &logged
}

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func statsAt(end int) string {
	return fmt.Sprintf(`{"last1min":{"start":%d,"end":%d}}`, end-60, end)
}

func TestReceiverPaths(t *testing.T) {
	for _, dir := range []string{"/data/", "/skyaware/data/", "/tar1090/data/"} {
		t.Run(dir, func(t *testing.T) {
			f := newFake(t)
			f.set(dir+"stats.json", testdata(t, "stats_fa.json"))
			f.set(dir+"receiver.json", testdata(t, "receiver.json"))
			f.set("/status.json", testdata(t, "status_piaware.json"))
			addr := f.srv.URL + dir + "aircraft.json"
			r, logged := newTest(&addr)
			r.Update(context.Background(), t0)
			if s := takeStats(r); s == nil || s.Window() != 60 {
				t.Errorf("stats: %+v", s)
			}
			if p := taken[r].place; !located(r) || *p.Lat != 50 || *p.Lon != 8 {
				t.Errorf("location: %+v", p)
			}
			if len(*logged) != 0 {
				t.Errorf("logged: %v", *logged)
			}
		})
	}
}

func TestReceiverSchedule(t *testing.T) {
	f := newFake(t)
	f.set("/data/stats.json", statsAt(1000))
	f.set("/data/receiver.json", `{"lat":50,"lon":8}`)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	for d := time.Duration(0); d < 2*time.Hour; d += checkEvery {
		f.set("/data/stats.json", statsAt(1000+60*int(d/time.Minute)+60*int(d%time.Minute/(30*time.Second))))
		r.Update(context.Background(), t0.Add(d))
	}
	if s, rc := f.count("/data/stats.json"), f.count("/data/receiver.json"); s != 120 || rc != 120 {
		t.Errorf("requests: stats %d (want 120), receiver %d (want 120)", s, rc)
	}
	r.Update(context.Background(), t0.Add(-time.Hour+45*time.Second)) // clock set back
	if s, rc := f.count("/data/stats.json"), f.count("/data/receiver.json"); s != 121 || rc != 121 {
		t.Errorf("after clock change: stats %d, receiver %d", s, rc)
	}
}

func TestStatsDue(t *testing.T) {
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }
	for _, c := range []struct {
		last, now float64
		due       bool
	}{
		{5, 25, false}, {5, 35, false}, {5, 89, false}, {5, 90, true},
		{90.2, 149.9, false}, {90.2, 150.1, true}, {90.2, 212, true},
	} {
		if got := statsDue(at(c.last), at(c.now)); got != c.due {
			t.Errorf("last %v, now %v: %v", c.last, c.now, got)
		}
	}
}

// Without new statistics the request is repeated within the minute, and a minute that
// stays without is logged with its reason, once per outage.
func TestReceiverRepeatsForNewStatistics(t *testing.T) {
	const path = "/data/stats.json"
	f := newFake(t)
	f.set("/data/receiver.json", `{"lat":50,"lon":8}`)
	f.set("/status.json", `{}`)
	addr := f.srv.URL + "/data/aircraft.json"
	r, logged := newTest(&addr)
	run := func(from, to time.Duration) {
		for d := from; d < to; d += checkEvery {
			r.Update(context.Background(), t0.Add(d))
		}
	}
	const m, s = time.Minute, time.Second
	got := func(end float64) {
		t.Helper()
		if st := takeStats(r); st == nil || *st.End != end {
			t.Errorf("want the window ending %v, got %+v", end, st)
		}
	}
	f.set(path, statsAt(1000))
	run(0, m)
	got(1000)

	run(m, m+40*s) // renewed late
	f.set(path, statsAt(1060))
	run(m+40*s, 2*m)
	got(1060)

	f.setCode(path, http.StatusInternalServerError) // a failed request
	run(2*m, 2*m+35*s)
	f.setCode(path, 0)
	f.set(path, statsAt(1120))
	run(2*m+35*s, 3*m)
	got(1120)
	if n := len(*logged); n != 1 || !strings.Contains((*logged)[0], "stats.json not available") {
		t.Fatalf("logged %v", *logged)
	}

	before := f.count(path)
	run(3*m, 6*m) // three minutes without
	if n := f.count(path) - before; n != 3*5 {
		t.Errorf("%d requests in three minutes, want 5 each", n)
	}
	if n := len(*logged); n != 2 || !strings.Contains((*logged)[1], "not renewed") {
		t.Fatalf("logged %v", *logged)
	}
	f.set(path, statsAt(1180))
	run(6*m, 7*m)
	got(1180)

	f.set(path, `{"last1min":{"start":1230,"end":1240}}`)
	run(7*m, 8*m+s)
	f.set(path, statsAt(1300))
	run(8*m+5*s, 9*m)
	got(1300)
	f.set(path, `{"last1min":{"start":1230}}`)
	run(9*m, 10*m+s)
	if n := len(*logged); n != 4 || !strings.Contains((*logged)[2], "too short (10 s)") || !strings.Contains((*logged)[3], "no end") {
		t.Errorf("logged %v", *logged)
	}
	for _, l := range (*logged)[1:] {
		if strings.Contains(l, "http") || strings.Contains(l, "50") {
			t.Errorf("address or location in %q", l)
		}
	}
}

func TestReceiverWindowOnlyOnce(t *testing.T) {
	f := newFake(t)
	f.set("/data/stats.json", statsAt(1000))
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	ctx := context.Background()
	r.Update(ctx, t0)
	if takeStats(r) == nil {
		t.Fatal("no stats")
	}
	if takeStats(r) != nil {
		t.Error("taken twice")
	}
	r.Update(ctx, t0.Add(time.Minute+30*time.Second)) // same window again
	if takeStats(r) != nil {
		t.Error("old window returned again")
	}
	f.set("/data/stats.json", statsAt(1060))
	r.Update(ctx, t0.Add(2*time.Minute+30*time.Second))
	if s := takeStats(r); s == nil || *s.End != 1060 {
		t.Errorf("new window: %+v", s)
	}
	f.set("/data/stats.json", `{}`) // no window at all
	r.Update(ctx, t0.Add(3*time.Minute+30*time.Second))
	if takeStats(r) != nil {
		t.Error("stats without end returned")
	}
}

func TestReceiver404LoggedOnce(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, logged := newTest(&addr)
	for d := time.Duration(0); d <= 3*time.Hour; d += time.Minute {
		r.Update(context.Background(), t0.Add(d))
	}
	if len(*logged) != 3 {
		t.Errorf("want one message per file, got %v", *logged)
	}
	if n := f.count("/data/receiver.json"); n != 181 {
		t.Errorf("receiver.json asked %d times, want once a minute (181)", n)
	}
	if located(r) || takeStats(r) != nil {
		t.Error("values without files")
	}
}

func TestReceiverFailureRetriesAndKeepsLocation(t *testing.T) {
	f := newFake(t)
	f.set("/data/receiver.json", `{"lat":50,"lon":8}`)
	f.setCode("/data/receiver.json", http.StatusInternalServerError)
	addr := f.srv.URL + "/data/aircraft.json"
	r, logged := newTest(&addr)
	ctx := context.Background()
	r.Update(ctx, t0)
	f.setCode("/data/receiver.json", 0)
	r.Update(ctx, t0.Add(time.Minute))
	if !located(r) {
		t.Fatal("not retried after a minute")
	}
	f.set("/data/receiver.json", `{broken`)
	r.Update(ctx, t0.Add(time.Minute+time.Hour))
	if !located(r) {
		t.Error("location lost after a broken answer")
	}
	n := 0
	for _, m := range *logged {
		if strings.Contains(m, "receiver.json") {
			n++
		}
	}
	if n != 2 { // failed, worked, failed again
		t.Errorf("receiver.json logged %d times: %v", n, *logged)
	}
}

func TestReceiverAddressChange(t *testing.T) {
	f := newFake(t)
	f.set("/data/stats.json", statsAt(1000))
	f.set("/data/receiver.json", `{"lat":50,"lon":8}`)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	ctx := context.Background()
	r.Update(ctx, t0)
	if !located(r) {
		t.Fatal("no location")
	}
	addr = f.srv.URL + "/tar1090/data/aircraft.json"
	takeStats(r)
	// The new address delivers a window with the same end, which counts.
	f.set("/tar1090/data/stats.json", statsAt(1000))
	r.Update(ctx, t0.Add(checkEvery))
	if takeStats(r) == nil {
		t.Error("new address not asked at once")
	}
	if f.count("/tar1090/data/receiver.json") != 1 {
		t.Error("receiver.json of the new address not asked")
	}
}

func TestReceiverAnswerForOldAddressDropped(t *testing.T) {
	var mu sync.Mutex
	var addr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		mu.Lock()
		addr = "http://192.0.2.1/data/aircraft.json" // changes while the request runs
		mu.Unlock()
		fmt.Fprint(w, `{"lat":50,"lon":8,"last1min":{"start":1,"end":61}}`)
	}))
	defer srv.Close()
	addr = srv.URL + "/data/aircraft.json"
	r := NewReceiver(func() string { mu.Lock(); defer mu.Unlock(); return addr })
	r.OnFile = func(src string, _ []byte, _ time.Time) { t.Errorf("answer of the old address kept: %s", src) }
	r.Update(context.Background(), t0)
}

func TestReceiverTooLarge(t *testing.T) {
	f := newFake(t)
	f.set("/data/receiver.json", `{"lat":50,"lon":8}`+strings.Repeat(" ", maxBody))
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	r.Update(context.Background(), t0)
	if located(r) {
		t.Error("oversized answer accepted")
	}
}

func TestReceiverWithoutAddress(t *testing.T) {
	addr := ""
	r, logged := newTest(&addr)
	r.Update(context.Background(), t0)
	if len(*logged) != 0 || takeStats(r) != nil {
		t.Errorf("replay: %v", *logged)
	}
}

func hostAt(temp, load float64, stamp int) string {
	return fmt.Sprintf(`{"cpu_temp_celcius":%v,"cpu_load_percent":%v,"time":%d}`, temp, load, stamp)
}

func wantHost(t *testing.T, r *Receiver, now time.Time, temp, cpu float64) {
	t.Helper()
	gt, gc := host(r, now)
	if gt == nil || gc == nil || *gt != temp || *gc != cpu {
		t.Errorf("host at %v: %v %v, want %v %v", now.Sub(t0), gt, gc, temp, cpu)
	}
}

func wantNoHost(t *testing.T, r *Receiver, now time.Time) {
	t.Helper()
	if temp, cpu := host(r, now); temp != nil || cpu != nil {
		t.Errorf("host values at %v: %v %v", now.Sub(t0), temp, cpu)
	}
}

func TestReceiverHost(t *testing.T) {
	f := newFake(t)
	f.set("/status.json", testdata(t, "status_piaware.json"))
	addr := f.srv.URL + "/skyaware/data/aircraft.json"
	r, _ := newTest(&addr)
	ctx := context.Background()
	r.Update(ctx, t0)
	wantNoHost(t, r, t0) // the file might be a leftover
	f.set("/status.json", hostAt(53, 18, 1700000005))
	at := t0.Add(checkEvery)
	r.Update(ctx, at)
	wantHost(t, r, at, 53, 18)
	wantHost(t, r, at.Add(-time.Millisecond), 53, 18)

	// The file is no longer renewed: asked with every check, valid for 30 s.
	for d := checkEvery; d <= time.Minute; d += checkEvery {
		r.Update(ctx, at.Add(d))
	}
	wantHost(t, r, at.Add(hostMaxAge), 53, 18)
	wantNoHost(t, r, at.Add(hostMaxAge+time.Second))
	if n := f.count("/status.json"); n != 14 {
		t.Errorf("%d requests, want one per check (14)", n)
	}
	f.set("/status.json", hostAt(54, 19, 1700000070))
	r.Update(ctx, at.Add(2*time.Minute))
	wantHost(t, r, at.Add(2*time.Minute), 54, 19)
}

func TestReceiverHostValues(t *testing.T) {
	for name, c := range map[string]struct {
		fields    string
		temp, cpu bool
	}{
		"limits low":    {`"cpu_temp_celcius":-40,"cpu_load_percent":0`, true, true},
		"limits high":   {`"cpu_temp_celcius":150,"cpu_load_percent":100`, true, true},
		"below":         {`"cpu_temp_celcius":-41,"cpu_load_percent":-1`, false, false},
		"above":         {`"cpu_temp_celcius":151,"cpu_load_percent":101`, false, false},
		"wrong types":   {`"cpu_temp_celcius":"52","cpu_load_percent":[17]`, false, false},
		"null":          {`"cpu_temp_celcius":null,"cpu_load_percent":null`, false, false},
		"only the load": {`"cpu_load_percent":17`, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			addr := f.srv.URL + "/data/aircraft.json"
			r, _ := newTest(&addr)
			for i := 0; i < 2; i++ {
				f.set("/status.json", fmt.Sprintf(`{%s,"time":%d}`, c.fields, i))
				r.Update(context.Background(), t0.Add(time.Duration(i)*checkEvery))
			}
			temp, cpu := host(r, t0.Add(checkEvery))
			if (temp != nil) != c.temp || (cpu != nil) != c.cpu {
				t.Errorf("temp %v, cpu %v", temp, cpu)
			}
		})
	}
}

func TestReceiverHostWithoutTime(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	for i, body := range []string{
		`{"cpu_temp_celcius":50}`, `{"cpu_temp_celcius":51}`,
		`{"cpu_temp_celcius":52,"time":"1"}`, `{"cpu_temp_celcius":53,"time":"2"}`,
	} {
		f.set("/status.json", body)
		at := t0.Add(time.Duration(i) * checkEvery)
		r.Update(context.Background(), at)
		wantNoHost(t, r, at)
	}
}

func TestReceiverHostFailures(t *testing.T) {
	for name, body := range map[string]string{"404": "", "no JSON": "<html>", "array": "[1]", "null": "null"} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.set("/data/receiver.json", `{}`)
			f.set("/data/stats.json", statsAt(1000))
			if body != "" {
				f.set("/status.json", body)
			}
			addr := f.srv.URL + "/data/aircraft.json"
			r, logged := newTest(&addr)
			ctx := context.Background()
			end := 10 * time.Minute
			for d := time.Duration(0); d < end; d += checkEvery {
				f.set("/data/stats.json", statsAt(1000+int(d/checkEvery)))
				r.Update(ctx, t0.Add(d))
			}
			if n := f.count("/status.json"); n != 10 {
				t.Errorf("%d requests in ten minutes, want one per minute", n)
			}
			wantNoHost(t, r, t0.Add(end))
			n := 0
			for _, m := range *logged {
				if strings.Contains(m, statusFile) {
					n++
				}
			}
			if n != 1 {
				t.Errorf("logged %d times: %v", n, *logged)
			}
			// Back again: asked with every check from then on.
			f.set("/status.json", hostAt(50, 10, 1))
			r.Update(ctx, t0.Add(end))
			f.set("/status.json", hostAt(50, 10, 2))
			r.Update(ctx, t0.Add(end+checkEvery))
			wantHost(t, r, t0.Add(end+checkEvery), 50, 10)
		})
	}
}

func TestReceiverHostAddressChange(t *testing.T) {
	f, g := newFake(t), newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		f.set("/status.json", hostAt(50, 10, i))
		r.Update(ctx, t0.Add(time.Duration(i)*checkEvery))
	}
	wantHost(t, r, t0.Add(checkEvery), 50, 10)
	addr = g.srv.URL + "/data/aircraft.json"
	wantNoHost(t, r, t0.Add(checkEvery)) // gone at once
	// The first answer of the new address does not count as a change.
	g.set("/status.json", hostAt(60, 20, 99))
	r.Update(ctx, t0.Add(2*checkEvery))
	wantNoHost(t, r, t0.Add(2*checkEvery))
	g.set("/status.json", hostAt(60, 20, 100))
	r.Update(ctx, t0.Add(3*checkEvery))
	wantHost(t, r, t0.Add(3*checkEvery), 60, 20)
}

func TestReceiverHostAnswerForOldAddressDropped(t *testing.T) {
	var mu sync.Mutex
	var addr, other string
	stamp := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if q.URL.Path != "/status.json" {
			http.NotFound(w, q)
			return
		}
		stamp++
		if stamp == 2 {
			addr = other // changes while the request runs
		}
		fmt.Fprint(w, hostAt(50, 10, stamp))
	}))
	defer srv.Close()
	addr, other = srv.URL+"/data/aircraft.json", "http://192.0.2.1/data/aircraft.json"
	r := NewReceiver(func() string { mu.Lock(); defer mu.Unlock(); return addr })
	r.Logf = func(string, ...interface{}) {}
	r.Update(context.Background(), t0)
	r.Update(context.Background(), t0.Add(checkEvery))
	wantNoHost(t, r, t0.Add(checkEvery))
	if r.hostTime != nil {
		t.Error("answer of the old address kept")
	}
}

func TestRootURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:8080/data/aircraft.json":          "http://192.168.1.10:8080/status.json",
		"http://192.168.1.10:8080/skyaware/data/aircraft.json": "http://192.168.1.10:8080/status.json",
		"http://example.com":                                   "http://example.com/status.json",
		"http://example.com/x/data.json?k=1":                   "http://example.com/status.json?k=1",
	} {
		if got, err := rootURL(in, statusFile); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}

func TestSiblingURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:8080/data/aircraft.json": "http://192.168.1.10:8080/data/stats.json",
		"http://example.com/aircraft.json":            "http://example.com/stats.json",
		"http://example.com":                          "http://example.com/stats.json",
		"http://example.com/x/data.json?k=1":          "http://example.com/x/stats.json?k=1",
	} {
		if got, err := siblingURL(in, statsFile); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}

// writeStatus writes a local status.json changed at mod.
func writeStatus(t *testing.T, path, body string, mod time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestReceiverStatusFileFirst(t *testing.T) {
	for name, c := range map[string]struct {
		local    bool
		age      time.Duration
		fromFile bool
	}{
		"this computer, fresh":      {true, 0, true},
		"this computer, 30 s old":   {true, hostMaxAge, true},
		"this computer, 31 s old":   {true, hostMaxAge + time.Second, false},
		"other computer, fresh":     {false, 0, false},
		"this computer, future too": {true, -hostMaxAge - time.Second, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			addr := f.srv.URL + "/data/aircraft.json"
			r, _ := newTest(&addr)
			r.statusPath = filepath.Join(t.TempDir(), "status.json")
			r.isLocal = func(string) bool { return c.local }
			ctx := context.Background()
			for i := 0; i < 2; i++ {
				at := t0.Add(time.Duration(i) * checkEvery)
				writeStatus(t, r.statusPath, fmt.Sprintf(`{"piaware_version":"file","time":%d}`, i), at.Add(-c.age))
				f.set("/status.json", fmt.Sprintf(`{"piaware_version":"net","time":%d}`, i))
				r.Update(ctx, at)
			}
			h := r.HostInfo(t0.Add(checkEvery))
			want := "net"
			if c.fromFile {
				want = "file"
			}
			if h == nil || h.PiAwareVersion != want {
				t.Fatalf("got %+v, want from %s", h, want)
			}
			if n := f.count("/status.json"); (n == 0) != c.fromFile {
				t.Errorf("%d requests over the network", n)
			}
		})
	}
}

func TestReceiverStatusFileMissing(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	r.statusPath = filepath.Join(t.TempDir(), "status.json") // not there
	r.isLocal = func(string) bool { return true }
	for i := 0; i < 2; i++ {
		r.Update(context.Background(), t0.Add(time.Duration(i)*time.Minute))
	}
	if r.HostInfo(t0.Add(time.Minute)) != nil {
		t.Error("values without file and network")
	}
	if n := f.count("/status.json"); n != 2 {
		t.Errorf("%d requests over the network, want 2", n)
	}
}

func TestReceiverHostInfo(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	ctx := context.Background()
	f.set("/status.json", `{"cpu_temp_celcius":50,"time":1}`)
	r.Update(ctx, t0)
	f.set("/status.json", `{"cpu_temp_celcius":50,"time":2}`)
	r.Update(ctx, t0.Add(checkEvery))
	if h := r.HostInfo(t0.Add(checkEvery)); h == nil || h.Temp == nil || *h.Temp != 50 || h.CPU != nil || h.Services != nil {
		t.Errorf("file with a temperature only: %+v", h)
	}
	f.set("/status.json", testdata(t, "status_piaware.json"))
	at := t0.Add(2 * checkEvery)
	r.Update(ctx, at)
	h := r.HostInfo(at)
	if h == nil || len(h.Services) != 4 || h.Uptime == nil || *h.Uptime != 86461 || h.Temp == nil || h.CPU == nil {
		t.Fatalf("%+v", h)
	}
	h.Services[0].Message = "changed"
	if r.HostInfo(at).Services[0].Message == "changed" {
		t.Error("HostInfo shares its list")
	}
	if r.HostInfo(at.Add(hostMaxAge+time.Second)) != nil {
		t.Error("values after the file stopped changing")
	}
}

// The decoder that receiver.json names is known without PiAware, kept over a failure and forgotten when the
// file is gone or the address changes.
func TestReceiverDecoder(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	at := t0
	want := func(what, decoder string) {
		t.Helper()
		r.Update(context.Background(), at)
		got := ""
		if h := r.HostInfo(at); h != nil {
			got = h.Decoder
		}
		if got != decoder {
			t.Errorf("%s: %q, want %q", what, got, decoder)
		}
		at = at.Add(receiverEvery)
	}
	want("no file", "")
	f.set("/data/receiver.json", `{"version":"dump1090-aw 0.9.0"}`)
	want("named", "dump1090-aw 0.9.0")
	f.setCode("/data/receiver.json", http.StatusInternalServerError)
	want("failure", "dump1090-aw 0.9.0")
	f.setCode("/data/receiver.json", http.StatusNotFound)
	want("file gone", "")
	f.setCode("/data/receiver.json", 0)
	want("back", "dump1090-aw 0.9.0")
	f.set("/data/receiver.json", `{"version":"11.1"}`)
	want("only a number", "")
	f.set("/data/receiver.json", `{"version":"dump1090-aw 0.9.0"}`)
	want("named again", "dump1090-aw 0.9.0")
	addr = f.srv.URL + "/other/aircraft.json"
	if h := r.HostInfo(at); h != nil {
		t.Errorf("after a new address: %+v", h)
	}
}

// dump1090-fa and our receiver write to the same place: after switching, the status page shows
// the running one at once, and after a minute if nobody has told us.
func TestReceiverRefresh(t *testing.T) {
	f := newFake(t)
	addr := f.srv.URL + "/data/aircraft.json"
	r, _ := newTest(&addr)
	f.set("/data/receiver.json", `{"version":"11.1"}`)
	f.set("/data/stats.json", `{"latest":{"start":990,"end":1000},"last1min":{"start":940,"end":1000},"total":{"start":500,"end":1000}}`)
	r.Update(context.Background(), t0)
	if h := r.HostInfo(t0); h == nil || h.Decoder != "" || h.DecoderUptime == nil {
		t.Fatalf("dump1090-fa: %+v", h)
	}
	f.set("/data/receiver.json", `{"version":"dump1090-aw 1.1.1"}`)
	r.Update(context.Background(), t0.Add(checkEvery))
	if h := r.HostInfo(t0.Add(checkEvery)); h == nil || h.Decoder != "" {
		t.Fatalf("asked again too early: %+v", h)
	}
	r.Refresh()
	r.Update(context.Background(), t0.Add(2*checkEvery))
	if h := r.HostInfo(t0.Add(2 * checkEvery)); h == nil || h.Decoder != "dump1090-aw 1.1.1" || h.DecoderUptime != nil {
		t.Errorf("after switching: %+v", h)
	}
	f.set("/data/receiver.json", `{"version":"11.1"}`)
	at := t0.Add(2*checkEvery + time.Minute)
	r.Update(context.Background(), at)
	if h := r.HostInfo(at); h != nil && h.Decoder != "" {
		t.Errorf("switched by hand: %+v", h)
	}
}
