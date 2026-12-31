package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/store"
)

// Monday 2 November 2026, 12:00:30 in Europe/Berlin.
var metricsNow = time.Date(2026, 11, 2, 12, 0, 30, 0, berlin)

// metricsSrc holds one minute row per minute with 600 messages (10/s) and 5 aircraft from
// start to end, and the hours made of them.
type metricsSrc struct {
	hours, mins []*figures.Block
	cs          int64
	exact       bool // give only the parts asked for, like the store
}

func newMetricsSrc(start, end time.Time) *metricsSrc {
	s := &metricsSrc{cs: start.Unix()}
	hours := map[int64]*figures.Block{}
	for ts := figures.Start(start.Unix(), 60); ts < end.Unix(); ts += 60 {
		m := figures.NewBlock(ts, figures.Minute)
		m.Messages = 600
		m.SetMinute(ts)
		m.Vals[metrics.Aircraft].Take(5)
		s.mins = append(s.mins, m)
		h := figures.Start(ts, 3600)
		if hours[h] == nil {
			hours[h] = figures.NewBlock(h, figures.Hour)
			s.hours = append(s.hours, hours[h])
		}
		hours[h].Messages += 600
		hours[h].SetMinute(ts)
		hours[h].Vals[metrics.Aircraft].Take(5)
	}
	return s
}

func (s *metricsSrc) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	src := s.hours
	if res == figures.Minute {
		src = s.mins
	}
	var out []*figures.Block
	for _, b := range src {
		if b.TS >= from && b.TS < to && (res != figures.Minute || b.TS >= metricsNow.Unix()-int64(figures.KeepMinutes/time.Second)) {
			c := b.Clone()
			if s.exact && need&store.NeedHist == 0 {
				c.Hist = map[int]int64{}
			}
			if s.exact && need&store.NeedVals == 0 {
				c.Vals = [metrics.NumKeys]figures.Val{}
			}
			out = append(out, c)
		}
	}
	return out, true, nil
}

func (s *metricsSrc) CountStart() (int64, error) { return s.cs, nil }

func metricsServer(src *metricsSrc) *Server {
	return &Server{Now: func() time.Time { return metricsNow },
		Query: &query.Q{Src: src, Now: func() time.Time { return metricsNow }}}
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

// Each key alone gives the answer it gives when every part of the rows is read, also with rows
// of 1.x (days before, then hours with their minutes).
func TestMetricsReadsOnlyNeededParts(t *testing.T) {
	src := newMetricsSrc(metricsNow.AddDate(0, 0, -9), metricsNow.Add(-time.Minute))
	mins := src.mins[:0]
	for i, b := range src.mins {
		if i%4 == 0 { // fewer rows keep the test short
			mins = append(mins, b)
		}
	}
	src.mins = mins
	old := metricsNow.AddDate(0, 0, -4).Unix()
	for i, b := range append(append([]*figures.Block{}, src.hours...), src.mins...) {
		b.Old = b.TS < figures.Start(old, 3600)
		b.PosADSB, b.PosMLAT = int64(20+i%7), int64(i%5)
		b.Messages += int64(i % 50)
		b.Range(float64(20000+i%60*4000), -1, b.TS)
		b.Range(float64(90000+i%11*9000), -1, b.TS)
		b.Vals[metrics.Signal].Take(float64(-i % 30))
	}
	for d := int64(1); d <= 5; d++ {
		b := figures.NewBlock(figures.Start(src.cs, 86400)-d*86400, 86400)
		b.Old, b.Messages, b.PosADSB = true, 1e6*d, 1000*d
		b.Hist[3], b.RangeMaxM, b.RangeMaxTS = 1000*d, 19000, b.TS
		b.SetMinute(b.TS)
		b.Vals[metrics.Aircraft].Take(float64(d))
		src.hours = append([]*figures.Block{b}, src.hours...)
	}
	src.cs = src.hours[0].TS
	whole, exact := metricsServer(src), *src
	exact.exact = true
	needed := metricsServer(&exact)
	for k := metrics.Key(0); int(k) < metrics.NumKeys; k++ {
		for _, rg := range []string{"range=1h&ref7=", "range=24h&ref7=", "range=7d", "range=max"} {
			if strings.HasSuffix(rg, "ref7=") {
				rg += k.String()
			}
			c1, want := getMetrics(t, whole, "keys="+k.String()+"&"+rg)
			c2, got := getMetrics(t, needed, "keys="+k.String()+"&"+rg)
			if c1 != http.StatusOK || c2 != http.StatusOK || !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: different (%d, %d)", k, rg, c1, c2)
			}
		}
	}
}

// Offline the last minute is no current value (SPEC 3); the curves stay.
func TestMetricsOffline(t *testing.T) {
	s := metricsServer(newMetricsSrc(metricsNow.Add(-2*time.Hour), metricsNow.Add(-time.Minute)))
	var fail error
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Poller = poller.New(func(context.Context) ([]byte, error) { return []byte(`{"now":1,"messages":1,"aircraft":[]}`), fail }, nil)
	s.Poller.Interval = time.Millisecond
	s.Poller.MaxBackoff = time.Millisecond
	last := func(online bool) *float64 {
		t.Helper()
		poll, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		defer stop()
		s.Poller.Run(poll)
		if s.Poller.Status().Online != online {
			t.Fatalf("%+v", s.Poller.Status())
		}
		code, d := getMetrics(t, s, "range=1h&keys=msgs")
		if code != 200 || filled(d.Series["msgs"].Avg) == 0 || !d.Recent["msgs"] {
			t.Errorf("online %v: %d, %+v", online, code, d)
		}
		return d.Last["msgs"]
	}
	if v := last(true); v == nil || *v != 10 {
		t.Errorf("online: %v", v)
	}
	fail = errors.New("connection refused")
	if v := last(false); v != nil {
		t.Errorf("offline: %v as current", *v)
	}
}

// Back after an outage, a minute from before it is no current value either; a single failed fetch changes nothing.
func TestMetricsBackAfterOutage(t *testing.T) {
	for _, c := range []struct {
		lost, back time.Duration // before now; the last finished minute began 90 s ago
		shown      bool
	}{{40 * time.Second, 20 * time.Second, false}, {90 * time.Second, 20 * time.Second, false}, {40 * time.Second, 38 * time.Second, true}, {120 * time.Second, 70 * time.Second, false}, {120 * time.Second, 95 * time.Second, true}} {
		// The receiver's clock against that of this computer: a little off, it gives the times of the minutes;
		// far off, the clock of this computer does (count.TrustWithin). Without a start the outage was there before.
		for _, v := range []struct {
			off, wrong time.Duration
			start      bool
		}{{0, 0, true}, {30 * time.Second, 0, true}, {-30 * time.Second, 0, true}, {0, 20 * time.Minute, true}, {0, -20 * time.Minute, true}, {0, 0, false}} {
			s := metricsServer(newMetricsSrc(metricsNow.Add(-2*time.Hour), metricsNow.Add(-time.Minute)))
			at, fail := metricsNow, error(nil)
			s.Poller = poller.New(func(context.Context) ([]byte, error) {
				return fmt.Appendf(nil, `{"now":%d,"messages":1,"aircraft":[]}`, at.Add(v.wrong).Unix()), fail
			}, nil)
			s.Poller.Now = func() time.Time { return at.Add(-v.off) }
			s.Now = func() time.Time { return metricsNow.Add(-v.off) }
			s.Poller.Interval, s.Poller.MaxBackoff = time.Millisecond, time.Millisecond
			poll := func(before time.Duration, err error) {
				at, fail = metricsNow.Add(-before), err
				ctx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer stop()
				s.Poller.Run(ctx)
			}
			if v.start {
				poll(200*time.Second, nil)
			}
			poll(c.lost, errors.New("connection refused"))
			poll(c.back, nil)
			_, d := getMetrics(t, s, "range=1h&keys=msgs")
			if got := d.Last["msgs"] != nil; got != c.shown {
				t.Errorf("lost %v, back %v before now, %+v: shown %v", c.lost, c.back, v, got)
			}
		}
	}
}

func TestMetricsAllRanges(t *testing.T) {
	s := metricsServer(newMetricsSrc(metricsNow.AddDate(0, 0, -40), metricsNow.Add(-time.Minute)))
	for _, c := range []struct {
		rg     string
		points int
		step   int64
	}{
		{"1h", 60, 60}, {"6h", 360, 60}, {"24h", 720, 120}, {"7d", 672, 900}, {"30d", 720, 3600}, // whole minutes only
	} {
		code, d := getMetrics(t, s, "range="+c.rg+"&keys=msgs,noise,aircraft,msgs_per_ac")
		if code != 200 {
			t.Fatal(c.rg, code)
		}
		m := d.Series["msgs"]
		if len(d.T) != c.points || len(m.Avg) != c.points || len(m.Min) != c.points || len(m.Max) != c.points || d.StepS != c.step || !d.DBOK {
			t.Errorf("%s: %d points, step %d, db %v", c.rg, len(d.T), d.StepS, d.DBOK)
		}
		if n := filled(m.Avg); n < c.points-2 {
			t.Errorf("%s: %d of %d filled", c.rg, n, c.points)
		}
		if v := m.Avg[c.points/2]; v == nil || *v != 10 {
			t.Errorf("%s: msgs %v, want 10", c.rg, v)
		}
		if v := d.Series["msgs_per_ac"].Avg[c.points/2]; v == nil || *v != 2 {
			t.Errorf("%s: msgs_per_ac %v, want 2", c.rg, v)
		}
		if filled(d.Series["noise"].Avg) != 0 {
			t.Errorf("%s: noise has values", c.rg)
		}
		if d.Last["msgs"] == nil || *d.Last["msgs"] != 10 || !d.Recent["msgs"] || d.Recent["noise"] || d.Last["noise"] != nil {
			t.Errorf("%s: last %v recent %v", c.rg, d.Last, d.Recent)
		}
		if sm := d.Summary["msgs"]; sm == nil || sm.Low == nil || sm.Avg == nil || sm.High == nil || *sm.Low != 10 || *sm.Avg != 10 || *sm.High != 10 {
			t.Errorf("%s: summary %+v, want 10 10 10", c.rg, sm)
		}
		if d.Summary["noise"] != nil {
			t.Errorf("%s: summary of a key without values", c.rg)
		}
		if d.PartialSince != nil || d.Hourly {
			t.Errorf("%s: partial %v hourly %v", c.rg, d.PartialSince, d.Hourly)
		}
		for i := 1; i < len(d.T); i++ {
			if d.T[i]-d.T[i-1] != c.step*1000 {
				t.Fatalf("%s: step %d between %d and %d", c.rg, c.step, i-1, i)
			}
		}
	}
	// The first step begins at the step, not at a 5 minute mark.
	_, d := getMetrics(t, s, "range=1h&keys=msgs")
	if want := metricsNow.Add(-time.Hour).Truncate(time.Minute).UnixMilli(); d.T[0] != want {
		t.Errorf("first step %d, want %d", d.T[0], want)
	}
}

func TestMetricsMaxAndWindow(t *testing.T) {
	s := metricsServer(newMetricsSrc(metricsNow.AddDate(0, 0, -40), metricsNow.Add(-time.Minute)))
	code, d := getMetrics(t, s, "range=max&keys=msgs")
	if code != 200 || d.StepS != 86400 || len(d.T) < 40 || len(d.T) > 42 || !d.Hourly {
		t.Errorf("max: %d, step %d, %d points, hourly %v", code, d.StepS, len(d.T), d.Hourly)
	}
	// A window of a day more than 31 days back: hourly values, steps of at least an hour.
	code, d = getMetrics(t, s, "from=2026-09-28&to=2026-09-28&keys=msgs")
	if code != 200 || !d.Hourly || d.StepS != 3600 {
		t.Errorf("old day: %d, hourly %v step %d", code, d.Hourly, d.StepS)
	}
	// A recent day, 2-minute steps; the 25-hour day of the change of time works too.
	code, d = getMetrics(t, s, "from=2026-10-25&to=2026-10-25&keys=msgs")
	if code != 200 || d.StepS != 120 || len(d.T) != 25*30 {
		t.Errorf("day of the time change: %d, step %d, %d points", code, d.StepS, len(d.T))
	}
	code, d = getMetrics(t, s, "from=2026-10-26&to=2026-11-01&keys=msgs")
	if code != 200 || d.StepS != 900 {
		t.Errorf("week window: %d, step %d", code, d.StepS)
	}
	code, d = getMetrics(t, s, "from=2026-10-05&to=2026-11-02&keys=msgs")
	if code != 200 || d.StepS != 3600 {
		t.Errorf("month window: %d, step %d", code, d.StepS)
	}
	code, d = getMetrics(t, s, "from=2026-09-01&to=2026-11-02&keys=msgs")
	if code != 200 || d.StepS != 86400 || len(d.T) != 63 {
		t.Errorf("long window: %d, step %d, %d points", code, d.StepS, len(d.T))
	}
}

func TestMetricsReferenceAndPartial(t *testing.T) {
	s := metricsServer(newMetricsSrc(metricsNow.AddDate(0, 0, -10), metricsNow.Add(-time.Minute)))
	code, d := getMetrics(t, s, "range=6h&keys=msgs&ref7=msgs")
	if code != 200 || d.Ref == nil || len(d.Ref.Avg) != len(d.T) {
		t.Fatalf("ref: %d %+v", code, d.Ref)
	}
	if v := d.Ref.Avg[10]; v == nil || *v != 10 || *d.Ref.Min[10] != 10 || *d.Ref.Max[10] != 10 {
		t.Errorf("ref value %v", v)
	}
	// Counting began 10 days back: the 30d range starts before it.
	_, d = getMetrics(t, s, "range=30d&keys=msgs")
	if filled(d.Series["msgs"].Avg) < 200 {
		t.Errorf("30d: %d filled", filled(d.Series["msgs"].Avg))
	}
}

func TestMetricsBadQueries(t *testing.T) {
	s := metricsServer(newMetricsSrc(metricsNow.AddDate(0, 0, -2), metricsNow))
	for q, want := range map[string]int{
		"range=2h&keys=msgs":                               400,
		"keys=msgs":                                        400,
		"range=1h":                                         400,
		"range=1h&keys=nope":                               400,
		"range=1h&keys=msgs&ref7=nope":                     400,
		"range=7d&keys=msgs&ref7=msgs":                     400,
		"range=max&keys=msgs&ref7=msgs":                    400,
		"from=2026-10-01&to=2026-09-01&keys=msgs":          400,
		"from=x&to=2026-09-01&keys=msgs":                   400,
		"from=2024-01-01&to=2026-01-01&keys=msgs":          400,
		"from=2026-11-03&to=2026-11-04&keys=msgs":          400,
		"range=1h&from=2026-11-01&to=2026-11-02&keys=msgs": 400,
		"range=1h&keys=msgs&ref7=msgs":                     200,
		"range=24h&keys=msgs&ref7=msgs":                    200,
	} {
		if code, _ := getMetrics(t, s, q); code != want {
			t.Errorf("%s: %d, want %d", q, code, want)
		}
	}
	// The page shows the reason as it is.
	for path, want := range map[string]string{
		"/api/metrics?keys=msgs&from=2024-01-01&to=2026-01-01":  "Es lassen sich höchstens 400 Tage auf einmal zeigen.",
		"/api/reception?from=2024-01-01&to=2026-01-01":          "Es lassen sich höchstens 400 Tage auf einmal zeigen.",
		"/api/metrics/directions?from=2026-11-03&to=2026-11-04": "Der erste Tag liegt in der Zukunft.",
		"/api/reception?from=2026-10-01&to=2026-09-01":          "Bitte beide Tage wählen, den ersten nicht nach dem letzten.",
	} {
		req := httptest.NewRequest(http.MethodGet, path+"&lang=de", nil)
		req.RemoteAddr = "127.0.0.1:1"
		res := httptest.NewRecorder()
		s.Handler().ServeHTTP(res, req)
		if got := strings.TrimSpace(res.Body.String()); res.Code != 400 || got != want {
			t.Errorf("%s: %d %s", path, res.Code, got)
		}
	}
	// Without a reader the page is not available; only GET.
	if code, _ := getMetrics(t, &Server{}, "range=1h&keys=msgs"); code != http.StatusNotFound {
		t.Errorf("no query: %d", code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/metrics?range=1h&keys=msgs", nil)
	req.RemoteAddr = "127.0.0.1:1"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", res.Code)
	}
}

func TestParseMetricsQuery(t *testing.T) {
	cs := metricsNow.AddDate(0, -3, 0)
	m, err := parseMetricsQuery(url.Values{"range": {"max"}}, metricsNow, berlin, cs)
	if l := cs.In(berlin); err != nil || !m.r.From.Equal(time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, berlin)) || m.step != query.StepDay {
		t.Errorf("max: %v %+v", err, m)
	}
	m, _ = parseMetricsQuery(url.Values{"range": {"max"}}, metricsNow, berlin, metricsNow.AddDate(-3, 0, 0))
	if m.step != query.StepWeek {
		t.Errorf("max over 2 years: step %v", m.step)
	}
	m, _ = parseMetricsQuery(url.Values{"range": {"max"}}, metricsNow, berlin, time.Time{})
	if !m.r.From.Equal(metricsNow.AddDate(-1, 0, 0)) {
		t.Errorf("max without counting: %v", m.r.From)
	}
}

func TestReceptionAndDirections(t *testing.T) {
	src := newMetricsSrc(metricsNow.AddDate(0, 0, -40).Truncate(time.Hour), metricsNow.Add(-time.Minute))
	for _, h := range src.hours {
		h.Aircraft(1).Grp = figures.ADSB
		h.Aircraft(2).Grp = figures.MLAT
		h.DirHist[figures.DirBin(3, 2)] = 10
	}
	s := metricsServer(src)

	var d directionsDTO
	if code := getJSON(t, s, "/api/metrics/directions?range=24h", &d); code != 200 || len(d.Max) != 36 || len(d.Typical) != 36 {
		t.Fatalf("directions: %d %+v", code, d)
	}
	for i := range d.Max {
		if i == 3 {
			if d.Max[i] == nil || *d.Max[i] != 30000 || d.Typical[i] == nil || *d.Typical[i] != 25000 {
				t.Errorf("direction 3: %v %v", d.Max[i], d.Typical[i])
			}
		} else if d.Max[i] != nil || d.Typical[i] != nil {
			t.Errorf("direction %d has values", i)
		}
	}

	var r receptionResponse
	if code := getJSON(t, s, "/api/reception?range=24h", &r); code != 200 || len(r.Days) != 0 || r.Totals.Aircraft.Total != 2 {
		t.Fatalf("24h: %d, %d days, %+v", code, len(r.Days), r.Totals.Aircraft)
	}
	if r.Totals.Aircraft.Pct != [3]int{50, 50, 0} || r.Partial || r.CountStart == nil || !r.DBOK {
		t.Errorf("24h: %+v partial %v", r.Totals.Aircraft, r.Partial)
	}
	for _, rg := range []string{"range=7d", "range=30d", "range=max", "from=2026-10-26&to=2026-11-01"} {
		r = receptionResponse{}
		if code := getJSON(t, s, "/api/reception?"+rg, &r); code != 200 {
			t.Fatal(rg, code)
		}
		if len(r.Days) < 6 || r.Totals.Days != len(r.Days) {
			t.Errorf("%s: %d days", rg, len(r.Days))
		}
		var msgs int64
		var news, mins int
		for _, d := range r.Days {
			msgs += d.Messages
			news += d.New
			mins += int(d.Minutes)
		}
		if msgs != r.Totals.Messages || news != r.Totals.Aircraft.Total || int64(mins) != r.Totals.Minutes || r.Totals.Messages != r.Totals.Minutes*600 {
			t.Errorf("%s: sums %d/%d messages, %d/%d new", rg, msgs, r.Totals.Messages, news, r.Totals.Aircraft.Total)
		}
		if a := r.Totals.Avail; a < 99 || a > 100 || r.Totals.Expected+1 < r.Totals.Minutes {
			t.Errorf("%s: availability %v, expected %d minutes %d", rg, a, r.Totals.Expected, r.Totals.Minutes)
		}
		if last := r.Days[len(r.Days)-1]; strings.HasPrefix(rg, "range") && (!last.Today || last.Date != "2026-11-02") {
			t.Errorf("%s: last day %+v", rg, last)
		}
	}
	// The window of 7 days is cut at its start by the range, not by the 5 minute marks.
	r = receptionResponse{}
	getJSON(t, s, "/api/reception?range=7d", &r)
	if want := metricsNow.Add(-7 * 24 * time.Hour).Truncate(15 * time.Minute).UnixMilli(); r.Start != want || !r.Days[0].Cut {
		t.Errorf("7d starts %d, want %d; cut %v", r.Start, want, r.Days[0].Cut)
	}
	// Counting began later than the range: partial.
	late := metricsServer(newMetricsSrc(metricsNow.Add(-3*time.Hour), metricsNow.Add(-time.Minute)))
	r = receptionResponse{}
	getJSON(t, late, "/api/reception?range=24h", &r)
	if !r.Partial || r.Totals.Expected > 181 {
		t.Errorf("late start: partial %v expected %d", r.Partial, r.Totals.Expected)
	}
	for _, q := range []string{"/api/reception", "/api/reception?range=x", "/api/metrics/directions?range=2h"} {
		if code := getJSON(t, s, q, &r); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}

// An hour of 1.x is drawn in all its steps, but counts once in lowest, mean and highest.
func TestMetricsHourOfOldVersion(t *testing.T) {
	first := figures.Start(metricsNow.Unix(), figures.Hour) - 4*figures.Hour
	src := &metricsSrc{cs: first}
	for i, rate := range []int64{10, 40} {
		b := figures.NewBlock(first+int64(i)*figures.Hour, figures.Hour)
		b.Old, b.Messages = true, rate*3600
		for m := int64(0); m < 60; m++ {
			b.SetMinute(b.TS + m*60)
		}
		b.Vals[metrics.Signal] = figures.Val{Sum: float64(-rate) * 60, N: 60, Min: float32(-rate - 1), Max: float32(-rate + 1)}
		src.hours = append(src.hours, b)
	}
	// one minute of version 2 with 100 messages per second
	h, m := figures.NewBlock(first+2*figures.Hour, figures.Hour), figures.NewBlock(first+2*figures.Hour, figures.Minute)
	for _, b := range []*figures.Block{h, m} {
		b.Messages = 6000
		b.SetMinute(b.TS)
		b.Vals[metrics.Signal].Take(-7)
	}
	src.hours, src.mins = append(src.hours, h), append(src.mins, m)
	s := metricsServer(src)
	for _, c := range []struct {
		rg    string
		steps int
	}{{"6h", 121}, {"24h", 61}, {"7d", 9}} {
		_, d := getMetrics(t, s, "range="+c.rg+"&keys=msgs,signal")
		msgs, sig := d.Series["msgs"], d.Series["signal"]
		if n, k := filled(msgs.Avg), filled(sig.Min); n != c.steps || k != c.steps {
			t.Errorf("%s: %d and %d steps drawn, want %d", c.rg, n, k, c.steps)
		}
		if x := d.Summary["msgs"]; *x.Low != 10 || *x.Avg != 50 || *x.High != 100 {
			t.Errorf("%s: messages %v %v %v, want 10 50 100", c.rg, *x.Low, *x.Avg, *x.High)
		}
		if x := d.Summary["signal"]; *x.Low != -41 || *x.High != -7 || math.Abs(*x.Avg+3007./121) > 1e-4 {
			t.Errorf("%s: signal %v %v %v", c.rg, *x.Low, *x.Avg, *x.High)
		}
	}
}

// The running minute, of which only a part has been received, does not let the curves fall at their end.
func TestMetricsWithoutRunningMinute(t *testing.T) {
	src := newMetricsSrc(metricsNow.AddDate(0, 0, -2), metricsNow.Add(5*time.Minute))
	now := metricsNow.Add(2*time.Minute + 20*time.Second)
	for _, b := range src.mins {
		if b.TS == now.Truncate(time.Minute).Unix() {
			b.Messages /= 3
		}
	}
	s := metricsServer(src)
	s.Now = func() time.Time { return now }
	s.Query.Now = s.Now
	day := now.Format("2006-01-02")
	for _, rg := range []string{"range=1h", "range=6h", "range=24h", "from=" + day + "&to=" + day} {
		code, d := getMetrics(t, s, rg+"&keys=msgs")
		if code != 200 {
			t.Fatal(rg, code)
		}
		v := d.Series["msgs"].Avg
		if last := v[len(v)-1]; last == nil || *last != 10 || d.T[len(v)-1] >= now.Truncate(time.Minute).UnixMilli() {
			t.Errorf("%s: ends with %v at %v", rg, last, time.UnixMilli(d.T[len(v)-1]))
		}
	}
}
