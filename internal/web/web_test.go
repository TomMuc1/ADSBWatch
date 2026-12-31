package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/tracker"
)

var t0 = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func f(v float64) *float64 { return &v }

func newServer() *Server {
	tr := tracker.New(tracker.Config{})
	for i := 31; i > 0; i-- { // squawk 7700 counts as emergency after 30 s
		tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{{Hex: "bbbbbb", Squawk: "7700", MLAT: true, Seen: f(0)}}}, t0.Add(-time.Duration(i)*time.Second))
	}
	tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{
		{Hex: "3c6444", Flight: "DLH1", AltBaro: f(35000), GS: f(450), BaroRate: f(-600), Lat: f(50), Lon: f(8), Seen: f(1), SeenPos: f(2), Squawk: "1000"},
		{Hex: "aaaaaa", Ground: true, Seen: f(0)},
		{Hex: "bbbbbb", Squawk: "7700", MLAT: true, Seen: f(0)},
	}}, t0)
	p := poller.New(nil, nil)
	return &Server{Tracker: tr, Poller: p, Version: "test", Started: t0.Add(-time.Hour), Now: func() time.Time { return t0.Add(3 * time.Second) }}
}

func get(h http.Handler, path, remote string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = remote
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The browser asks whether its copy of a page is still the same and then gets no body.
func TestFilesHaveETag(t *testing.T) {
	h := newServer().Handler()
	for _, path := range []string{"/", "/chart.js", "/vendor/leaflet.js"} {
		w := get(h, path, "127.0.0.1:1")
		tag := w.Header().Get("ETag")
		if w.Code != 200 || len(tag) != 18 || w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s: %d %q", path, w.Code, tag)
		}
		for sent, want := range map[string]int{tag: 304, `"other"`: 200} {
			r := httptest.NewRequest("GET", path, nil)
			r.RemoteAddr = "127.0.0.1:1"
			r.Header.Set("If-None-Match", sent)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want || want == 304 && w.Body.Len() != 0 {
				t.Errorf("%s with %s: %d, want %d", path, sent, w.Code, want)
			}
		}
	}
	if w := get(h, "/nothing.js", "127.0.0.1:1"); w.Code != 404 || w.Header().Get("ETag") != "" {
		t.Errorf("missing file: %d %q", w.Code, w.Header().Get("ETag"))
	}
}

func TestPrivateOnly(t *testing.T) {
	h := newServer().Handler()
	for addr, want := range map[string]int{
		"127.0.0.1:1234": 200, "192.168.1.5:1": 200, "10.1.2.3:9": 200, "172.20.0.1:9": 200,
		"[fe80::1%en0]:5": 200, "[::1]:5": 200,
		"8.8.8.8:1": 403, "172.32.0.1:1": 403, "[2001:db8::1]:1": 403, "garbage": 403,
	} {
		if got := get(h, "/api/health", addr).Code; got != want {
			t.Errorf("%s: got %d, want %d", addr, got, want)
		}
	}
}

// The installer looks for exactly this text (pi/install.sh).
func TestHealthNamesTheVersion(t *testing.T) {
	s := newServer()
	s.Version = "2.1.0-test1"
	if got := get(s.Handler(), "/api/health", "127.0.0.1:1").Body.String(); !strings.Contains(got, `"version":"2.1.0-test1"`) {
		t.Errorf("health: %s", got)
	}
}

func TestIsPrivate(t *testing.T) {
	for ip, want := range map[string]bool{"fd12:3456::1": true, "fc00::1": true, "fe80::1": true, "2001:db8::1": false, "2a02::1": false, "fbff::1": false} {
		if IsPrivate(net.ParseIP(ip)) != want {
			t.Errorf("%s: private %v", ip, !want)
		}
	}
	if IsPrivate(nil) || IsPrivate(net.ParseIP("1.1.1.1")) || !IsPrivate(net.ParseIP("::ffff:192.168.1.1")) {
		t.Error("IsPrivate wrong")
	}
}

func TestAircraftAPI(t *testing.T) {
	w := get(newServer().Handler(), "/api/aircraft", "127.0.0.1:1")
	var got []AircraftDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 3 {
		t.Fatalf("err=%v body=%s", err, w.Body)
	}
	a, g, e := got[0], got[1], got[2] // sorted by hex: 3c6444, aaaaaa, bbbbbb
	if a.Hex != "3c6444" || *a.FL != 350 || int(*a.GSKmh) != 833 || a.Source != "ADS-B" || !a.PosFresh || a.Emergency {
		t.Errorf("a=%+v", a)
	}
	if v := *a.VRateMs; v > -3.04 || v < -3.06 {
		t.Errorf("vrate m/s=%v", v)
	}
	if !g.Ground || g.FL != nil || g.HasPos {
		t.Errorf("ground=%+v", g)
	}
	if !e.Emergency || e.Source != "ADS-B" { // it has no position that could come from MLAT
		t.Errorf("emergency=%+v", e)
	}
	if a.SeenS < 3.9 || a.SeenS > 4.1 {
		t.Errorf("seen_s=%v", a.SeenS)
	}
}

func TestAircraftTrailAPI(t *testing.T) {
	s := newServer()
	s.Tracker.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{
		{Hex: "3c6444", Lat: f(50.1234567), Lon: f(8.1), Ground: true, Seen: f(0), SeenPos: f(0)},
	}}, t0.Add(10*time.Second))
	h := s.Handler()
	w := get(h, "/api/aircraft/3c6444/trail", "127.0.0.1:1")
	want := `{"hex":"3c6444","points":[[50,8,10668],[50.12346,8.1,null]]}`
	if got := strings.TrimSpace(w.Body.String()); w.Code != 200 || got != want {
		t.Errorf("code=%d body=%s", w.Code, got)
	}
	// known aircraft without any position: empty list, not null
	if got := strings.TrimSpace(get(h, "/api/aircraft/bbbbbb/trail", "127.0.0.1:1").Body.String()); got != `{"hex":"bbbbbb","points":[]}` {
		t.Errorf("without position: %s", got)
	}
	for _, path := range []string{"/api/aircraft/ffffff/trail", "/api/aircraft/3c6444", "/api/aircraft/3c6444/",
		"/api/aircraft/3c6444/trail/x", "/api/aircraft/3c6444/other"} {
		if c := get(h, path, "127.0.0.1:1").Code; c != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, c)
		}
	}
	r := httptest.NewRequest("POST", "/api/aircraft/3c6444/trail", nil)
	r.RemoteAddr = "127.0.0.1:1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Errorf("POST = %d, want 404", rec.Code)
	}
}

func TestStatus(t *testing.T) {
	s := newServer()
	h := s.Handler()
	var st StatusDTO
	json.Unmarshal(get(h, "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if st.Aircraft != 3 || st.WithPosition != 1 || st.UptimeS != 3603 || st.Version != "test" || st.Bits != strconv.IntSize {
		t.Errorf("%+v", st)
	}
	// The pause function was removed (K2-1): old clients must not be able to stop polling.
	for _, path := range []string{"/api/pause", "/api/resume"} {
		r := httptest.NewRequest("POST", path, nil)
		r.RemoteAddr = "127.0.0.1:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, w.Code)
		}
	}
}

func TestIndexEmbedded(t *testing.T) {
	w := get(newServer().Handler(), "/", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ADSBWatch") {
		t.Errorf("code=%d", w.Code)
	}
}

func TestVendorLeafletEmbedded(t *testing.T) {
	h := newServer().Handler()
	for _, p := range []string{"/vendor/leaflet.js", "/vendor/leaflet.css"} {
		if w := get(h, p, "127.0.0.1:1"); w.Code != 200 || w.Body.Len() < 10000 {
			t.Errorf("%s: code=%d len=%d", p, w.Code, w.Body.Len())
		}
	}
}

func TestStreamSSE(t *testing.T) {
	s := newServer()
	s.StreamInterval = 20 * time.Millisecond
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	rd := bufio.NewReader(resp.Body)
	for i := 0; i < 3; i++ { // first event immediately, then periodic
		ev, _ := rd.ReadString('\n')
		data, _ := rd.ReadString('\n')
		rd.ReadString('\n') // blank separator
		if strings.TrimSpace(ev) != "event: update" || !strings.HasPrefix(data, "data: ") {
			t.Fatalf("event %d malformed: %q %q", i, ev, data)
		}
		var e StreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &e); err != nil {
			t.Fatal(err)
		}
		if len(e.Aircraft) != 3 || e.Status.Aircraft != 3 {
			t.Errorf("event %d: %+v", i, e.Status)
		}
	}
}

// A live page next to the settings, also on another device, learns of a change through the stream.
func TestStreamSaysConfigChanged(t *testing.T) {
	s := cfgServer(t)
	s.StreamInterval = 10 * time.Millisecond
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	next := func() int64 {
		rd.ReadString('\n')
		data, _ := rd.ReadString('\n')
		rd.ReadString('\n')
		var e StreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &e); err != nil {
			t.Fatal(err)
		}
		return e.Config
	}
	first := next()
	if first == 0 || next() != first {
		t.Fatal("changes by itself")
	}
	time.Sleep(2 * time.Millisecond)
	c := s.Config.Get()
	c.Zone.RadiusKm++
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	for i := 0; next() == first; i++ {
		if i > 20 {
			t.Fatal("no change in the stream")
		}
	}
}

func TestStreamStopsOnDisconnect(t *testing.T) {
	s := newServer()
	s.StreamInterval = 10 * time.Millisecond
	done := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.stream(w, r)
		close(done)
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	resp.Body.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream handler did not stop after client disconnect")
	}
}

func TestStatusIncludesDatabaseState(t *testing.T) {
	s := newServer()
	var st StatusDTO
	json.Unmarshal(get(s.Handler(), "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if st.DB != nil {
		t.Fatal("db must be omitted without a database")
	}
	s.DBStatus = func() DBStatusDTO { return DBStatusDTO{OK: false, Error: "weg", Buffered: 7, Path: "/x.db"} }
	st = StatusDTO{}
	json.Unmarshal(get(s.Handler(), "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if st.DB == nil || st.DB.OK || st.DB.Buffered != 7 || st.DB.Error != "weg" {
		t.Fatalf("%+v", st.DB)
	}
}

func TestStatusIncludesZoneCount(t *testing.T) {
	s := newServer()
	var st StatusDTO
	json.Unmarshal(get(s.Handler(), "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if st.InZone != 0 {
		t.Fatalf("in_zone without callback: %d", st.InZone)
	}
	s.InZone = func() int { return 3 }
	json.Unmarshal(get(s.Handler(), "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if st.InZone != 3 {
		t.Fatalf("in_zone: %d", st.InZone)
	}
}

func TestStatusReceiverHost(t *testing.T) {
	s := newServer()
	body := get(s.Handler(), "/api/status", "127.0.0.1:1").Body.String()
	if strings.Contains(body, "receiver_host") {
		t.Fatalf("receiver_host without callback: %s", body)
	}
	raw, err := os.ReadFile("../../testdata/status_piaware.json")
	if err != nil {
		t.Fatal(err)
	}
	h, err := adsb.ParseHost(raw)
	if err != nil {
		t.Fatal(err)
	}
	s.ReceiverHost = func(time.Time) *adsb.Host { return h }
	body = get(s.Handler(), "/api/status", "127.0.0.1:1").Body.String()
	for _, never := range []string{"site_url", "example.com", "00000"} {
		if strings.Contains(body, never) {
			t.Errorf("%q in the answer: %s", never, body)
		}
	}
	var st StatusDTO
	json.Unmarshal([]byte(body), &st)
	rh := st.ReceiverHost
	if rh == nil || len(rh.Services) != 4 || rh.Services[2].Name != "mlat" || rh.Services[2].Status != "amber" ||
		rh.PiAwareVersion != "11.1" || rh.Dump1090Version != "dump1090-fa 10.2" || rh.UptimeS == nil || *rh.UptimeS != 86461 {
		t.Fatalf("%+v", rh)
	}
	up, share := 3600.9, 0.25
	h.DecoderUptime, h.SamplesDropped, h.Decoder = &up, &share, "dump1090-aw 0.9.0"
	st = StatusDTO{}
	json.Unmarshal(get(s.Handler(), "/api/status", "127.0.0.1:1").Body.Bytes(), &st)
	if rh = st.ReceiverHost; rh == nil || rh.CPUPercent == nil || *rh.CPUPercent != 17 || rh.TempC == nil || *rh.TempC != 52.5 ||
		rh.DecoderUptimeS == nil || *rh.DecoderUptimeS != 3600 || rh.Decoder != "dump1090-aw 0.9.0" || rh.SamplesDropped == nil || *rh.SamplesDropped != 0.25 {
		t.Fatalf("%+v", rh)
	}
	s.ReceiverHost = func(time.Time) *adsb.Host { return nil }
	if body = get(s.Handler(), "/api/status", "127.0.0.1:1").Body.String(); strings.Contains(body, "receiver_host") {
		t.Fatalf("receiver_host while not valid: %s", body)
	}
}

func TestConvertStateGetOnly(t *testing.T) {
	h := newServer().Handler()
	if got := get(h, "/api/figures/convert", "127.0.0.1:1").Code; got != 200 {
		t.Errorf("GET: %d", got)
	}
	r := httptest.NewRequest("POST", "/api/figures/convert", nil)
	r.RemoteAddr = "127.0.0.1:1"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
}

// The source is that of the position, not that of the speed or the track.
func TestSourceOfPosition(t *testing.T) {
	doc := `{"now":1,"aircraft":[
{"hex":"000001","lat":50,"lon":8,"seen_pos":0,"mlat":["gs","track"]},{"hex":"000002","lat":50,"lon":8,"seen_pos":0,"mlat":["lat","lon","gs"]},
{"hex":"000003","lat":50,"lon":8,"seen_pos":0,"tisb":["lat","lon"]},{"hex":"000004","lat":50,"lon":8,"seen_pos":0,"tisb":["altitude"]}]}`
	snap, err := adsb.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	s := newServer()
	s.Tracker = tracker.New(tracker.Config{})
	s.Tracker.Update(snap, s.now())
	var got []AircraftDTO
	json.Unmarshal(get(s.Handler(), "/api/aircraft", "127.0.0.1:1").Body.Bytes(), &got)
	for i, want := range []string{"ADS-B", "MLAT", "TIS-B", "ADS-B"} {
		if len(got) != 4 || got[i].Source != want {
			t.Errorf("%d: %+v, want %s", i, got, want)
		}
	}
}
