package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/store"
	"adsbwatch/internal/sysinfo"
)

var berlin, _ = time.LoadLocation("Europe/Berlin")

// passServer returns a server with a small history: 3 passes, the second with a track and an alarm.
func passServer(t *testing.T) *Server {
	db, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	day := func(d string) int64 {
		x, _ := time.ParseInLocation("2006-01-02 15:04", d, berlin)
		return x.UnixMilli()
	}
	for i, r := range []struct {
		hex, cs, start string
		dist, h        float64
		em             int
	}{
		{"3c6444", "DLH100", "2026-11-20 10:00", 900, 700, 0},
		{"4d21a2", "=EVIL1", "2026-11-21 10:00", 500, 300, 1},
		{"abc123", "", "2026-11-22 10:00", 2000, 1200, 0},
	} {
		st := day(r.start)
		if _, err := db.SQL.Exec(`INSERT INTO passes(id,hex,callsign,first_ts,last_ts,min_dist_m,min_height_m,max_height_m,emergency,squawks,position_count)
			VALUES (?,?,?,?,?,?,?,?,?,?,2)`, i+1, r.hex, r.cs, st, st+60000, r.dist, r.h, r.h+50, r.em, "1000,7700"); err != nil {
			t.Fatal(err)
		}
	}
	st := day("2026-11-21 10:00")
	db.SQL.Exec(`INSERT INTO positions(pass_id,ts,lat,lon,alt_geom_ft,height_m,height_src,dist_m) VALUES (2,?,50.1,8.2,1000,300,'GPS',500),(2,?,50.2,8.3,1100,310,'GPS',600)`, st, st+1000)
	db.SQL.Exec(`INSERT INTO alarms(pass_id,rule_name,ts,recipients,status,attempt,hex,trigger_ts) VALUES (2,'Tief',?,'a@b.de','gesendet',1,'4d21a2',?)`, st+500, st+500)
	s := newServer()
	s.DB = func() (*store.DB, error) { return db, nil }
	return s
}

func getJSON(t *testing.T, s *Server, path string, into interface{}) int {
	w := get(s.Handler(), path, "127.0.0.1:1")
	if w.Code == 200 && into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatalf("%s: %v\n%s", path, err, w.Body)
		}
	}
	return w.Code
}

type passList struct {
	Total, Page int
	More        bool
	Prev, Next  *string
	Passes      []struct {
		ID  int64
		Hex string
	}
}

func TestPassesSearchAndPaging(t *testing.T) {
	s := passServer(t)
	var l passList
	if c := getJSON(t, s, "/api/passes", &l); c != 200 || l.Total != 3 || l.More || l.Prev != nil || l.Next != nil || l.Passes[0].Hex != "abc123" {
		t.Fatalf("default: %d %+v", c, l)
	}
	cases := map[string]int{
		"/api/passes?max_dist_km=1":                 2,
		"/api/passes?max_dist_km=0,6&emergency=1":   1,
		"/api/passes?max_height_m=500":              1,
		"/api/passes?alarm=1":                       1,
		"/api/passes?callsign=dlh":                  1,
		"/api/passes?from=2026-11-21&to=2026-11-21": 1, // bare end date = through that day
		"/api/passes?from=2026-11-21T10:30":         1,
		"/api/passes?hex=zzz":                       0,
	}
	for path, want := range cases {
		var l passList
		if c := getJSON(t, s, path, &l); c != 200 || l.Total != want || len(l.Passes) != want {
			t.Errorf("%s: %d total=%d", path, c, l.Total)
		}
	}
	var asc passList
	getJSON(t, s, "/api/passes?sort=min_dist_m&order=asc", &asc)
	if asc.Passes[0].Hex != "4d21a2" {
		t.Errorf("sort: %+v", asc)
	}
	for _, bad := range []string{"/api/passes?from=gestern", "/api/passes?max_dist_km=x", "/api/passes?sort=id%3Bx", "/api/passes?page=0", "/api/passes?after=x", "/api/passes?before=1:y", "/api/passes?format=x&page=abc"} {
		if c := getJSON(t, s, bad, nil); c != 400 {
			t.Errorf("%s: %d", bad, c)
		}
	}
}

func TestPassesCSVExportNeutralisesFormulas(t *testing.T) {
	s := passServer(t)
	w := get(s.Handler(), "/api/passes?format=csv&order=asc", "127.0.0.1:1")
	body := w.Body.String()
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !strings.Contains(w.Header().Get("Content-Disposition"), "overflights.csv") {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "id,first_seen") {
		t.Fatalf("lines: %q", lines)
	}
	if !strings.Contains(lines[2], "'=EVIL1") || strings.Contains(lines[2], ",=EVIL1") {
		t.Errorf("formula not neutralised: %s", lines[2])
	}
	if !strings.Contains(lines[1], "2026-11-20 10:00:00") || !strings.Contains(lines[2], ",yes,1000 7700,yes,") {
		t.Errorf("content: %s | %s", lines[1], lines[2])
	}
}

func TestPassDetailTrackLookup(t *testing.T) {
	s := passServer(t)
	var d struct {
		Pass   struct{ Hex string }
		Alarms []struct{ Rule, Status string }
	}
	if c := getJSON(t, s, "/api/passes/2", &d); c != 200 || d.Pass.Hex != "4d21a2" || len(d.Alarms) != 1 || d.Alarms[0].Rule != "Tief" {
		t.Fatalf("detail: %d %+v", c, d)
	}
	var tr struct{ Positions []struct{ Lat float64 } }
	if c := getJSON(t, s, "/api/passes/2/track", &tr); c != 200 || len(tr.Positions) != 2 || tr.Positions[1].Lat != 50.2 {
		t.Fatalf("track: %d %+v", c, tr)
	}
	st := time.Date(2026, 11, 21, 9, 0, 0, 500_000_000, time.UTC).UnixMilli() // 10:00:00.5 Berlin
	var p struct{ ID int64 }
	if c := getJSON(t, s, "/api/passes/lookup?hex=4D21A2&ts="+itoa(st), &p); c != 200 || p.ID != 2 {
		t.Errorf("lookup: %d %+v", c, p)
	}
	for path, want := range map[string]int{
		"/api/passes/99": 404, "/api/passes/abc": 404, "/api/passes/2/foo": 404, "/api/passes/lookup?hex=zz&ts=1": 404,
		"/api/passes/lookup?hex=zz": 400, "/api/passes/2/track?format=xml": 400,
	} {
		if c := getJSON(t, s, path, nil); c != want {
			t.Errorf("%s: %d want %d", path, c, want)
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestTrackGPXAndCSV(t *testing.T) {
	s := passServer(t)
	w := get(s.Handler(), "/api/passes/2/track?format=gpx", "127.0.0.1:1")
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "gpx") || !strings.Contains(b, `<trkpt lat="50.100000" lon="8.200000"><ele>304.8</ele><time>2026-11-21T09:00:00.000Z</time>`) ||
		strings.Count(b, "<trkpt") != 2 || !strings.Contains(b, "<name>=EVIL1 4D21A2</name>") || !strings.Contains(w.Header().Get("Content-Disposition"), "track-2-4d21a2.gpx") {
		t.Errorf("gpx: %d\n%s", w.Code, b)
	}
	w = get(s.Handler(), "/api/passes/2/track?format=csv", "127.0.0.1:1")
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if w.Code != 200 || len(lines) != 3 || !strings.HasPrefix(lines[1], "2026-11-21 10:00:00,50.100000,8.200000,,1000,300.0,GPS,500") {
		t.Errorf("csv: %d %q", w.Code, lines)
	}
}

func TestPassesDBUnavailable(t *testing.T) {
	s := newServer()
	if c := getJSON(t, s, "/api/passes", nil); c != 404 {
		t.Errorf("no DB configured: %d", c)
	}
	s.DB = func() (*store.DB, error) { return nil, errors.New("weg") }
	for _, p := range []string{"/api/passes", "/api/passes/1", "/api/passes/1/track", "/api/passes/lookup?hex=a&ts=1"} {
		if c := getJSON(t, s, p, nil); c != 503 {
			t.Errorf("%s: %d", p, c)
		}
	}
	r := httptestPost(s, "/api/passes")
	if r != 405 {
		t.Errorf("POST: %d", r)
	}
}

func httptestPost(s *Server, path string) int {
	return post(s, path, "application/json").Code
}

func TestStatsAPI(t *testing.T) {
	s := passServer(t)
	s.Now = func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) }
	var st struct {
		Step  string
		T     []int64
		Total struct{ Passes, Aircraft, Alarms int }
		Alt   struct{ Width float64 }
		Lists struct {
			Lowest []struct{ Hex string }
		}
	}
	if c := getJSON(t, s, "/api/stats", &st); c != 200 || st.Step != "day" || len(st.T) != 30 || st.Total.Passes != 3 || st.Total.Aircraft != 3 ||
		st.Total.Alarms != 1 || len(st.Lists.Lowest) != 3 || st.Lists.Lowest[0].Hex != "4d21a2" || st.Alt.Width != 250 {
		t.Fatalf("stats: %d %+v", c, st)
	}
	if c := getJSON(t, s, "/api/stats?range=24h&units=aviation", &st); c != 200 || st.Step != "hour" || len(st.T) != 24 || st.Total.Passes != 0 {
		t.Errorf("24h: %d %+v", c, st)
	}
	for p, want := range map[string]int{"/api/stats?range=2d": 400, "/api/stats?range=30D": 400, "/api/stats?range=max": 200} {
		if c := getJSON(t, s, p, nil); c != want {
			t.Errorf("%s: %d", p, c)
		}
	}
	if c := getJSON(t, newServer(), "/api/stats", nil); c != 404 {
		t.Errorf("no DB: %d", c)
	}
}

func TestSystemAPI(t *testing.T) {
	s := passServer(t)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	s.Version, s.Now, s.Started = "1.2.3", func() time.Time { return now }, now.Add(-90*time.Second)
	s.Events = func(n int) ([]store.Event, error) {
		return []store.Event{{TS: 5, Level: "warn", Message: "hallo"}}, nil
	}
	s.DBStatus = func() DBStatusDTO { return DBStatusDTO{Path: filepath.Join(t.TempDir(), "x.db")} }
	var j struct {
		Version string
		UptimeS int64  `json:"uptime_s"`
		Mem     uint64 `json:"mem_sys_bytes"`
		Disk    struct {
			Free uint64 `json:"free_bytes"`
		}
		Events []struct{ Message string }
	}
	if c := getJSON(t, s, "/api/system", &j); c != 200 || j.UptimeS != 90 || j.Mem == 0 || j.Disk.Free == 0 || len(j.Events) != 1 || j.Events[0].Message != "hallo" {
		t.Fatalf("%d %+v", c, j)
	}
	if body := get(s.Handler(), "/api/system", "127.0.0.1:1").Body.String(); strings.Contains(body, `"pi"`) {
		t.Errorf("pi without values: %s", body)
	}
	cpu := 15.0
	snap := &sysinfo.Snapshot{CPU: &cpu, Power: &sysinfo.Undervoltage{}}
	s.System = func() *sysinfo.Snapshot { return snap }
	want := `"pi":{"cpu_pct":15,"sd_card":false,"undervoltage":{"now":false,"seen":false}}`
	if body := get(s.Handler(), "/api/system", "127.0.0.1:1").Body.String(); !strings.Contains(body, want) {
		t.Errorf("pi: %s", body)
	}
	s.System = func() *sysinfo.Snapshot { return nil }
	if body := get(s.Handler(), "/api/system", "127.0.0.1:1").Body.String(); strings.Contains(body, `"pi"`) {
		t.Errorf("pi nil: %s", body)
	}
	s.Events = func(int) ([]store.Event, error) { return nil, errors.New("kaputt") }
	w := get(s.Handler(), "/api/system", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"events":[]`) || !strings.Contains(w.Body.String(), "events_error") {
		t.Errorf("events error: %d %s", w.Code, w.Body)
	}
	if c := httptestPost(s, "/api/system"); c != 405 {
		t.Errorf("POST: %d", c)
	}
}

func TestPassesFlightAltitude(t *testing.T) {
	s := passServer(t)
	type pass struct {
		MinH *float64 `json:"min_height_m"`
		MaxH *float64 `json:"max_height_m"`
	}
	var l struct{ Passes []pass }
	// newest first: abc123, 4d21a2 (300..350 m), 3c6444
	if c := getJSON(t, s, "/api/passes", &l); c != 200 || len(l.Passes) != 3 {
		t.Fatalf("%d %+v", c, l)
	}
	p := l.Passes[1]
	if p.MinH == nil || *p.MinH != 300 || *p.MaxH != 350 {
		t.Errorf("%+v", p)
	}
	w := get(s.Handler(), "/api/passes?format=csv", "127.0.0.1:1")
	if !strings.Contains(w.Body.String(), "min_altitude_m") || !strings.Contains(w.Body.String(), ",300,350,") ||
		strings.Contains(w.Body.String(), "haus") {
		t.Errorf("csv: %s", w.Body)
	}
}

// Many infos after a warning must not push it out of the list, and the summary counts the
// warnings and errors of the last 7 days (stored and still waiting ones).
func TestSystemAPIImportantEvents(t *testing.T) {
	s := passServer(t)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "ev.db")
	w := store.NewWriter(func() string { return path })
	if err := w.Flush(now.Add(-10 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(now) })
	w.SystemEvent(now.Add(-8*24*time.Hour), "error", "too old for the summary")
	w.SystemEvent(now.Add(-2*time.Hour), "warn", "the warning")
	for i := 0; i < 300; i++ { // written in parts: at most 200 events wait in memory
		w.SystemEvent(now.Add(-time.Hour+time.Duration(i)*time.Second), "info", fmt.Sprint("info ", i))
		if i%100 == 99 {
			if err := w.Flush(now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.SystemEvent(now.Add(-time.Second), "error", "waiting") // not written yet
	s.Events, s.ImportantEvents, s.EventCounts = w.Events, w.ImportantEvents, w.EventCounts

	var j struct {
		Events  []store.Event `json:"events"`
		Summary struct {
			Warn, Error store.EventCount
		} `json:"events_summary"`
	}
	if c := getJSON(t, s, "/api/system", &j); c != 200 {
		t.Fatal(c)
	}
	seen := map[string]int{}
	for i, e := range j.Events {
		seen[e.Message]++
		if i > 0 && e.TS > j.Events[i-1].TS {
			t.Fatalf("not newest first at %d", i)
		}
	}
	if seen["the warning"] != 1 || seen["too old for the summary"] != 1 || seen["waiting"] != 1 {
		t.Errorf("important events missing or doubled: %v", seen)
	}
	if len(j.Events) != EventsAll+2 { // 200 newest (incl. "waiting") + the two older important ones
		t.Errorf("len %d", len(j.Events))
	}
	if j.Summary.Warn != (store.EventCount{N: 1, LastTS: now.Add(-2 * time.Hour).UnixMilli()}) ||
		j.Summary.Error != (store.EventCount{N: 1, LastTS: now.Add(-time.Second).UnixMilli()}) {
		t.Errorf("summary %+v", j.Summary)
	}
}

func TestMergeEvents(t *testing.T) {
	e := func(ts int64, m string) store.Event { return store.Event{TS: ts, Level: "warn", Message: m} }
	a := []store.Event{e(9, "x"), e(5, "same"), e(5, "same")}
	b := []store.Event{e(5, "same"), e(5, "same"), e(5, "same"), e(1, "old")}
	got := mergeEvents(a, b)
	want := []store.Event{e(9, "x"), e(5, "same"), e(5, "same"), e(5, "same"), e(1, "old")}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v", got)
	}
}

// Paging by time uses the keys of the neighbouring pages; export reads in blocks and keeps the order.
func TestPassesKeyPagingAndExport(t *testing.T) {
	s := passServer(t)
	db, _ := s.DB()
	// 2500 more passes, some sharing one time
	tx, _ := db.SQL.Begin()
	for i := 0; i < 2500; i++ {
		tx.Exec(`INSERT INTO passes(id,hex,first_ts,last_ts,position_count) VALUES (?,?,?,?,1)`, 100+i, fmt.Sprintf("%06x", i), 1_800_000_000_000+int64(i/3)*1000, 0)
	}
	tx.Commit()
	var seen []int64
	path := "/api/passes?order=asc"
	for n := 0; n < 40; n++ {
		var l passList
		if c := getJSON(t, s, path, &l); c != 200 || l.Total != 2503 || l.More {
			t.Fatalf("%s: %d %+v", path, c, l)
		}
		for _, p := range l.Passes {
			seen = append(seen, p.ID)
		}
		if l.Next == nil {
			break
		}
		path = "/api/passes?order=asc&after=" + *l.Next
	}
	if len(seen) != 2503 {
		t.Fatalf("walked %d", len(seen))
	}
	// non-time sort: page numbers, no keys
	var l passList
	if c := getJSON(t, s, "/api/passes?sort=hex&order=asc&page=2", &l); c != 200 || l.Page != 2 || l.Next != nil || len(l.Passes) != 100 {
		t.Errorf("offset page: %d %+v", c, l)
	}
	w := get(s.Handler(), "/api/passes?format=csv&order=asc&sort=hex", "127.0.0.1:1")
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if w.Code != 200 || len(lines) != 2504 {
		t.Fatalf("csv: %d, %d lines", w.Code, len(lines))
	}
	if !strings.Contains(lines[1], "2026-11-20 10:00:00") {
		t.Errorf("csv in time order: %s", lines[1])
	}
}
