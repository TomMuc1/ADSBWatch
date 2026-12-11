package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
	"adsbwatch/internal/zone"
)

// The tests of this package run with Europe/Berlin as the zone of the system.
var berlin, _ = time.LoadLocation("Europe/Berlin")

func TestMain(m *testing.M) {
	os.Setenv("TZ", "Europe/Berlin")
	os.Exit(m.Run())
}

// Monday 2 November 2026, 12:00:30 in Europe/Berlin.
var metricsNow = time.Date(2026, 11, 2, 12, 0, 30, 0, berlin)

func msgsRecord(ts time.Time, v float32) *metrics.Record {
	r := &metrics.Record{TS: ts, Values: metrics.NoValues()}
	r.Values[metrics.Msgs] = metrics.Value{Avg: v, Min: v - 1, Max: v + 1}
	return r
}

// metricsDB is a database holding one record of resolution res every res seconds
// in [from, to), with msgs = value.
func metricsDB(t *testing.T, path string, res int64, from, to time.Time, value float32) {
	t.Helper()
	d, err := store.OpenMetrics(store.MetricsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	v := msgsRecord(from, value).Values
	data := v.Encode()
	for ts := from.Unix() - from.Unix()%res; ts < to.Unix(); ts += res {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO metrics(res, ts, data) VALUES (?,?,?)`, res, ts*1000, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func metricsServer(t *testing.T, path string) (*Server, *store.Writer) {
	t.Helper()
	w := store.NewWriter(func() string { return path })
	if err := w.Flush(metricsNow); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(metricsNow) })
	return &Server{Metrics: w, Now: func() time.Time { return metricsNow }}, w
}

func getMetrics(t *testing.T, s *Server, query string) (int, metricsDTO) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/metrics?"+query, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	var d metricsDTO
	if res.Code == http.StatusOK {
		if err := json.Unmarshal(res.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
	}
	return res.Code, d
}

func filled(s []*float64) (n int) {
	for _, v := range s {
		if v != nil {
			n++
		}
	}
	return
}

func TestMetricsAllRanges(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	// Minutes for the last two days, hours and 5 minutes for the time before.
	metricsDB(t, p, 3600, metricsNow.AddDate(0, -14, 0), metricsNow.Add(-48*time.Hour), 10)
	metricsDB(t, p, 300, metricsNow.AddDate(0, 0, -30), metricsNow.Add(-48*time.Hour), 10)
	metricsDB(t, p, 60, metricsNow.Add(-48*time.Hour), metricsNow.Add(-time.Minute), 10)
	s, _ := metricsServer(t, p)
	for _, c := range []struct {
		rg     string
		points int
		step   int64
	}{
		// the first step begins at the window start (windowStart), the last one holds now
		{"1h", 61, 60}, {"6h", 361, 60}, {"24h", 721, 120}, {"7d", 673, 900}, {"30d", 721, 3600},
	} {
		code, d := getMetrics(t, s, "range="+c.rg+"&keys=msgs,noise")
		if code != 200 {
			t.Fatal(c.rg, code)
		}
		m := d.Series["msgs"]
		if len(d.T) != c.points || len(m.Avg) != c.points || len(m.Min) != c.points || len(m.Max) != c.points || d.StepS != c.step || !d.DBOK {
			t.Errorf("%s: %d points, step %d, db %v", c.rg, len(d.T), d.StepS, d.DBOK)
		}
		// No gaps, apart from the steps after the newest record.
		if n := filled(m.Avg); n < c.points-2 {
			t.Errorf("%s: %d of %d filled", c.rg, n, c.points)
		}
		if m.Avg[1] == nil || *m.Avg[1] != 10 || *m.Min[1] != 9 || *m.Max[1] != 11 {
			t.Errorf("%s: values %v", c.rg, m.Avg[1])
		}
		if filled(d.Series["noise"].Avg) != 0 {
			t.Errorf("%s: noise invented", c.rg)
		}
		for i := 1; i < len(d.T); i++ {
			if g := d.T[i] - d.T[i-1]; c.step < 86400 && g != c.step*1000 {
				t.Fatalf("%s: step of %d ms", c.rg, g)
			}
		}
		if l := d.Last["msgs"]; l == nil || *l != 10 || d.Last["noise"] != nil {
			t.Errorf("%s: last %v", c.rg, d.Last)
		}
	}
	// 14 months of data: days.
	_, d := getMetrics(t, s, "range=max&keys=msgs")
	if d.StepS != 86400 || len(d.T) < 420 || len(d.T) > 435 {
		t.Errorf("max: %d points, step %d", len(d.T), d.StepS)
	}
}

func TestMetricsDaysAndWeeksFollowBerlin(t *testing.T) {
	// Across the end of summer time (25 October 2026).
	days := stepStarts(time.Date(2026, 10, 23, 13, 0, 0, 0, berlin), metricsNow, dayStep, berlin)
	if len(days) != 11 {
		t.Fatalf("%d days", len(days))
	}
	for _, ms := range days {
		if l := time.UnixMilli(ms).In(berlin); l.Hour() != 0 || l.Minute() != 0 {
			t.Errorf("day starts at %v", l)
		}
	}
	if g := time.Duration(days[3]-days[2]) * time.Millisecond; g != 25*time.Hour {
		t.Errorf("25 October has %v", g)
	}
	weeks := stepStarts(time.Date(2026, 10, 18, 23, 59, 0, 0, berlin), metricsNow, weekStep, berlin)
	var dates []string
	for _, ms := range weeks {
		l := time.UnixMilli(ms).In(berlin)
		if l.Weekday() != time.Monday || l.Hour() != 0 {
			t.Errorf("week starts at %v", l)
		}
		dates = append(dates, l.Format("01-02"))
	}
	if len(weeks) != 4 || dates[0] != "10-12" || dates[3] != "11-02" {
		t.Errorf("weeks %v", dates)
	}
	// More than two years of data: "max" shows weeks.
	p := filepath.Join(t.TempDir(), "m.db")
	metricsDB(t, p, 3600, metricsNow.AddDate(-2, 0, -10), metricsNow.AddDate(-2, 0, -9), 3)
	s, _ := metricsServer(t, p)
	_, d := getMetrics(t, s, "range=max&keys=msgs")
	if d.StepS != 7*86400 || len(d.T) < 104 || filled(d.Series["msgs"].Avg) < 1 || filled(d.Series["msgs"].Avg) > 2 {
		t.Errorf("max: %d points, step %d, filled %d", len(d.T), d.StepS, filled(d.Series["msgs"].Avg))
	}
}

func TestMetricsMaxIsAtLeastAYearWide(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	metricsDB(t, p, 3600, metricsNow.AddDate(0, -3, 0), metricsNow.AddDate(0, -3, 1), 3)
	s, _ := metricsServer(t, p)
	_, d := getMetrics(t, s, "range=max&keys=msgs")
	if d.StepS != 86400 || len(d.T) != 365 || filled(d.Series["msgs"].Avg) == 0 {
		t.Errorf("max: %d points from %d, step %d", len(d.T), d.T[0], d.StepS)
	}
}

func TestMetricsGapsAndFuture(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	base := metricsNow.Truncate(time.Minute)
	metricsDB(t, p, 60, base.Add(-50*time.Minute), base.Add(-40*time.Minute), 4)
	metricsDB(t, p, 60, base.Add(-20*time.Minute), base.Add(-10*time.Minute), 6)
	metricsDB(t, p, 60, base.Add(time.Hour), base.Add(2*time.Hour), 99)
	s, _ := metricsServer(t, p)
	_, d := getMetrics(t, s, "range=1h&keys=msgs")
	m := d.Series["msgs"].Avg
	if n := filled(m); n != 20 {
		t.Errorf("%d filled", n)
	}
	if m[0] != nil || m[len(m)-1] != nil || d.Last["msgs"] != nil {
		t.Errorf("gaps filled or old value reported: %v %v %v", m[0], m[len(m)-1], d.Last["msgs"])
	}
}

func TestMetricsReference(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	day := 24 * time.Hour
	// The same two hours one, two and eight days ago; the eighth day does not count.
	for _, x := range []struct {
		days  int
		value float32
	}{{1, 10}, {2, 20}, {8, 1000}} {
		at := metricsNow.Add(-time.Duration(x.days) * day)
		metricsDB(t, p, 300, at.Add(-2*time.Hour), at, x.value)
	}
	s, _ := metricsServer(t, p)
	code, d := getMetrics(t, s, "range=1h&keys=msgs&ref7=msgs")
	if code != 200 || d.Ref == nil || len(d.Ref.Avg) != len(d.T) {
		t.Fatal(code, d.Ref)
	}
	if v := d.Ref.Avg[10]; v == nil || *v != 15 || *d.Ref.Min[10] != 9 || *d.Ref.Max[10] != 21 {
		t.Errorf("reference %v", v)
	}
	if _, d := getMetrics(t, s, "range=1h&keys=msgs"); d.Ref != nil {
		t.Error("reference without being asked for")
	}
}

func TestMetricsWithoutDatabase(t *testing.T) {
	w := store.NewWriter(func() string { return "/dev/null/nope/a.db" })
	w.Flush(metricsNow)
	w.AddMetrics(msgsRecord(metricsNow.Truncate(time.Minute).Add(-time.Minute), 8))
	s := &Server{Metrics: w, Now: func() time.Time { return metricsNow }}
	for _, rg := range []string{"1h", "24h", "30d", "max"} {
		code, d := getMetrics(t, s, "range="+rg+"&keys=msgs")
		if code != 200 || d.DBOK || filled(d.Series["msgs"].Avg) != 1 || d.Last["msgs"] == nil {
			t.Errorf("%s: %d %+v", rg, code, d)
		}
	}
	// No data at all.
	s.Metrics = store.NewWriter(func() string { return "/dev/null/nope/a.db" })
	if code, d := getMetrics(t, s, "range=max&keys=msgs"); code != 200 || len(d.T) != 365 || d.StepS != 86400 || filled(d.Series["msgs"].Avg) != 0 {
		t.Errorf("empty: %d %+v", code, d)
	}
}

func TestMetricsBadRequests(t *testing.T) {
	s, _ := metricsServer(t, filepath.Join(t.TempDir(), "m.db"))
	for _, q := range []string{"", "range=2h&keys=msgs", "range=1h", "range=1h&keys=msgs,nope", "range=1h&keys=msgs,",
		"range=1h&keys=msgs&ref7=nope", "range=7d&keys=msgs&ref7=msgs", "range=max&keys=msgs&ref7=msgs"} {
		if code, _ := getMetrics(t, s, q); code != 400 {
			t.Errorf("%q: %d", q, code)
		}
	}
	s.Metrics = nil
	if code, _ := getMetrics(t, s, "range=1h&keys=msgs"); code != 404 {
		t.Errorf("without source: %d", code)
	}
}

func TestMetricsNeverWrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	s, w := metricsServer(t, p)
	w.FlushOnRead = time.Nanosecond // any read through DB() would write
	w.Now = func() time.Time { return metricsNow.Add(time.Hour) }
	ts := metricsNow.Add(-5 * time.Minute)
	w.Add([]zone.Event{{Kind: zone.Started, Pass: zone.Pass{Key: 1, Hex: "abc123", FirstTS: ts, LastTS: ts},
		Samples: []zone.Sample{{TS: ts, Lat: 50, Lon: 8}}}})
	w.AddMetrics(msgsRecord(ts.Truncate(time.Minute), 8))
	for i := 0; i < 100; i++ {
		rg := []string{"1h", "24h", "30d", "max"}[i%4]
		q := "range=" + rg + "&keys=msgs"
		if i%4 < 2 {
			q += "&ref7=msgs"
		}
		if code, d := getMetrics(t, s, q); code != 200 || filled(d.Series["msgs"].Avg) != 1 {
			t.Fatal(rg, code)
		}
	}
	if st := w.Status(); st.Buffered != 1 {
		t.Fatalf("waiting positions: %d", st.Buffered)
	}
	d, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := store.OpenMetrics(store.MetricsPath(p))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var n, k int
	if err := d.SQL.QueryRow(`SELECT count(*) FROM passes`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d passes written: %v", n, err)
	}
	if err := m.SQL.QueryRow(`SELECT count(*) FROM metrics`).Scan(&k); err != nil || k != 0 {
		t.Fatalf("%d values written: %v", k, err)
	}
}

// Three years of history as the nightly run leaves it behind.
func TestMetricsSpeed(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	p := filepath.Join(t.TempDir(), "m.db")
	metricsDB(t, p, 3600, metricsNow.AddDate(-3, 0, 0), metricsNow.Add(-time.Hour), 10)
	metricsDB(t, p, 300, metricsNow.AddDate(0, 0, -30), metricsNow.Add(-5*time.Minute), 10)
	metricsDB(t, p, 60, metricsNow.Add(-48*time.Hour), metricsNow.Add(-time.Minute), 10)
	s, _ := metricsServer(t, p)
	for _, rg := range []string{"24h", "30d", "max"} {
		start := time.Now()
		if code, _ := getMetrics(t, s, "range="+rg+"&keys=msgs,aircraft,with_pos,range_max,signal,noise"); code != 200 {
			t.Fatal(rg, code)
		}
		d := time.Since(start)
		t.Logf("%s: %v", rg, d)
		if d > 2*time.Second {
			t.Errorf("%s took %v", rg, d)
		}
	}
}

func TestMetricsReceiverDevice(t *testing.T) {
	s, w := metricsServer(t, filepath.Join(t.TempDir(), "m.db"))
	r := msgsRecord(metricsNow.Add(-2*time.Minute).Truncate(time.Minute), 10)
	r.Values[metrics.RcvTemp] = metrics.Value{Avg: 52, Min: 51, Max: 53}
	r.Values[metrics.RcvCPU] = metrics.Value{Avg: 17, Min: 12, Max: 30}
	w.AddMetrics(r)
	code, d := getMetrics(t, s, "range=1h&keys=rcv_temp,rcv_cpu")
	if code != 200 {
		t.Fatal(code)
	}
	for key, want := range map[string]float64{"rcv_temp": 52, "rcv_cpu": 17} {
		if n := filled(d.Series[key].Avg); n != 1 {
			t.Errorf("%s: %d values", key, n)
		}
		if l := d.Last[key]; l == nil || *l != want {
			t.Errorf("%s: last %v", key, l)
		}
	}
}

// A receiver which has been off for 10 minutes left no values: msgs is not recent
// then, and the reception page hides nothing.
func TestMetricsRecentOffline(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	metricsDB(t, p, 60, metricsNow.Add(-time.Hour), metricsNow.Add(-10*time.Minute), 10)
	s, _ := metricsServer(t, p)
	code, got := getMetrics(t, s, "range=1h&keys=msgs")
	if code != 200 || got.Recent["msgs"] || filled(got.Series["msgs"].Avg) == 0 {
		t.Errorf("code %d, recent %v", code, got.Recent)
	}
}

func TestMetricsRecent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.db")
	// Only in the database: msgs until 2 minutes ago, noise until 10 minutes ago.
	metricsDB(t, p, 60, metricsNow.Add(-time.Hour), metricsNow.Add(-2*time.Minute), 10)
	d, err := store.OpenMetrics(store.MetricsPath(p))
	if err != nil {
		t.Fatal(err)
	}
	v := metrics.NoValues()
	v[metrics.Noise] = metrics.Value{Avg: -30, Min: -31, Max: -29}
	old := metricsNow.Add(-10 * time.Minute).Truncate(time.Minute)
	_, err = d.SQL.Exec(`INSERT OR REPLACE INTO metrics(res, ts, data) VALUES (?,?,?)`, 60, old.UnixMilli(), v.Encode())
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, _ := metricsServer(t, p)
	for _, rg := range []string{"1h", "30d", "max"} {
		code, got := getMetrics(t, s, "range="+rg+"&keys=msgs,noise")
		if code != 200 {
			t.Fatal(rg, code)
		}
		if !got.Recent["msgs"] || got.Recent["noise"] {
			t.Errorf("%s: recent %v", rg, got.Recent)
		}
	}
	if _, got := getMetrics(t, s, "range=1h&keys=noise"); filled(got.Series["noise"].Avg) == 0 {
		t.Error("the history of noise is gone")
	}
}

func TestDirectionsAPI(t *testing.T) {
	s, w := metricsServer(t, filepath.Join(t.TempDir(), "a.db"))
	add := func(ago time.Duration, sector int, v float32) {
		r := &metrics.Record{TS: metricsNow.Add(-ago).Truncate(time.Minute), Values: metrics.NoValues()}
		r.Values[int(metrics.RangeDir)+sector] = metrics.Value{Avg: v, Min: v, Max: v}
		w.AddMetrics(r)
	}
	add(3*time.Minute, 0, 100_000)
	add(2*time.Minute, 0, 300_000)
	add(4*time.Minute, 9, 50_000)
	add(2*time.Hour, 9, 90_000) // outside of 1h

	get := func(query string) (int, directionsDTO) {
		req := httptest.NewRequest(http.MethodGet, "/api/metrics/directions?"+query, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		res := httptest.NewRecorder()
		s.Handler().ServeHTTP(res, req)
		var d directionsDTO
		if res.Code == http.StatusOK {
			if err := json.Unmarshal(res.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
		}
		return res.Code, d
	}
	check := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || *got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	code, d := get("range=1h")
	if code != http.StatusOK || len(d.Max) != 36 || len(d.Typical) != 36 {
		t.Fatalf("%d %+v", code, d)
	}
	check("max north", d.Max[0], 300_000)
	check("typical north", d.Typical[0], 200_000)
	check("max east", d.Max[9], 50_000)
	if d.Max[1] != nil || d.Typical[1] != nil {
		t.Error("value in an empty direction")
	}
	for _, name := range []string{"6h", "24h", "7d", "30d", "max"} {
		code, d := get("range=" + name)
		if code != http.StatusOK {
			t.Fatalf("%s: %d", name, code)
		}
		check(name+" max east", d.Max[9], 90_000)
	}
	code, d = get("from=2026-10-31&to=2026-11-02")
	if code != http.StatusOK {
		t.Fatalf("window: %d", code)
	}
	check("window max east", d.Max[9], 90_000)
	for _, gone := range []string{"90d", "1y"} {
		if code, _ := get("range=" + gone); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", gone, code)
		}
	}
	if code, _ := get("range=2h"); code != http.StatusBadRequest {
		t.Errorf("unknown range: %d", code)
	}
}

// Windows of whole days (from and to): the step follows the length, the resolution the age.
func TestMetricsWindow(t *testing.T) {
	t.Setenv("TZ", "Europe/Berlin")
	p := filepath.Join(t.TempDir(), "m.db")
	metricsDB(t, p, 3600, metricsNow.AddDate(0, -14, 0), metricsNow.Add(-48*time.Hour), 10)
	metricsDB(t, p, 300, metricsNow.AddDate(0, 0, -30), metricsNow.Add(-48*time.Hour), 20)
	metricsDB(t, p, 60, metricsNow.Add(-48*time.Hour), metricsNow.Add(-time.Minute), 30)
	s, _ := metricsServer(t, p)
	for _, c := range []struct {
		q      string
		points int
		step   int64
		hourly bool
		value  float64 // msgs in the middle of the window
	}{
		{"from=2026-11-02&to=2026-11-02", 361, 120, false, 30}, // today: up to the step of 12:00
		{"from=2026-11-01&to=2026-11-01", 720, 120, false, 30}, // yesterday: minutes still there
		{"from=2026-10-20&to=2026-10-20", 288, 300, false, 20}, // 13 days ago: 5 minute values
		{"from=2026-10-20&to=2026-10-24", 480, 900, false, 20}, // five days, 15 minutes
		{"from=2026-10-10&to=2026-10-30", 505, 3600, false, 20}, // 21 days, one of them 25 hours
		{"from=2026-08-01&to=2026-08-31", 31, 86400, true, 10}, // 31 days, older than 29: hourly
		{"from=2026-08-04&to=2026-08-04", 24, 3600, true, 10},
	} {
		code, d := getMetrics(t, s, c.q+"&keys=msgs")
		if code != 200 {
			t.Fatalf("%s: %d", c.q, code)
		}
		m := d.Series["msgs"]
		if len(d.T) != c.points || d.StepS != c.step || d.Hourly != c.hourly {
			t.Errorf("%s: %d points, step %d, hourly %v", c.q, len(d.T), d.StepS, d.Hourly)
			continue
		}
		mid := m.Avg[len(m.Avg)/2]
		if mid == nil || *mid != c.value {
			t.Errorf("%s: middle value %v, want %v", c.q, mid, c.value)
		}
		// Exactly the days asked for: the series starts at midnight of the first day.
		first := time.UnixMilli(d.T[0]).In(berlin)
		if want := c.q[5:15]; first.Format("2006-01-02") != want {
			t.Errorf("%s: begins %s", c.q, first)
		}
	}
}

func TestMetricsWindowBadQuery(t *testing.T) {
	t.Setenv("TZ", "Europe/Berlin")
	s, _ := metricsServer(t, filepath.Join(t.TempDir(), "m.db"))
	for _, q := range []string{"from=2026-11-01", "to=2026-11-01", "from=x&to=y", "from=2026-11-02&to=2026-11-01",
		"from=2025-01-01&to=2026-11-01", "from=2026-11-03&to=2026-11-04", "from=2026-11-01&to=2026-11-02&range=24h",
		"from=2026-11-01&to=2026-11-02&ref7=msgs"} {
		if code, _ := getMetrics(t, s, q+"&keys=msgs"); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/metrics/directions?from=2026-11-02&to=2026-11-01", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Errorf("directions: %d", res.Code)
	}
	// 400 days are fine, 401 are not.
	if code, _ := getMetrics(t, s, "from=2025-09-29&to=2026-11-02&keys=msgs"); code != 200 {
		t.Errorf("400 days: %d", code)
	}
	if code, _ := getMetrics(t, s, "from=2025-09-28&to=2026-11-02&keys=msgs"); code != http.StatusBadRequest {
		t.Errorf("401 days: %d", code)
	}
}
