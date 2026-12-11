package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"adsbwatch/internal/daily"
	"adsbwatch/internal/store"
)

type fakeWindow struct {
	res     store.WindowResult
	err     error
	calls   int
	gotFrom time.Time
	gotTo   time.Time
}

func (f *fakeWindow) ReadWindow(from, to time.Time) (store.WindowResult, error) {
	f.calls++
	f.gotFrom, f.gotTo = from, to
	return f.res, f.err
}

func getWindow(t *testing.T, s *Server, query string) (int, windowDTO) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/reception/window?"+query, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	var d windowDTO
	if res.Code == http.StatusOK {
		if err := json.Unmarshal(res.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
	}
	return res.Code, d
}

// For every button the first step of the graphs begins exactly where the window of the
// totals begins, whatever the time of day.
func TestWindowStartIsFirstGraphStep(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	for _, now := range []time.Time{
		time.Date(2026, 12, 11, 12, 0, 0, 0, loc),
		time.Date(2026, 12, 11, 12, 7, 31, 0, loc),
		time.Date(2026, 3, 29, 3, 41, 59, 0, loc), // after the change of the clock
		time.Date(2026, 12, 11, 23, 59, 59, 0, time.FixedZone("x", 5*3600+1800)),
	} {
		for name, rg := range metricsRanges {
			if rg.span == 0 {
				continue
			}
			start := windowStart(now, rg)
			if first := stepStarts(rg.firstShown(now, loc), now, rg.step, loc)[0]; first != start.UnixMilli() {
				t.Errorf("%s at %v: graph begins %d, window %d", name, now, first, start.UnixMilli())
			}
			if start.After(now.Add(-rg.span)) || now.Add(-rg.span).Sub(start) >= lcmDuration(rg.step, slotLen) {
				t.Errorf("%s: start %v for now %v", name, start, now)
			}
			if start.UnixMilli()%(slotLen.Milliseconds()) != 0 {
				t.Errorf("%s: start not on a slot", name)
			}
		}
	}
}

func TestReceptionWindowTotalsAndCache(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 12, 11, 12, 7, 0, 0, loc)
	cur := now
	f := &fakeWindow{res: store.WindowResult{Messages: 900, Minutes: 30, PosADSB: 40, PosMLAT: 4,
		Distinct: [daily.Groups]int{2, 3, 10}, RangeM: 250e3, RangeTS: now.Add(-20 * time.Minute),
		Bands: [daily.NumBands]int64{5, 4, 3, 2, 1, 0}, Since: now.Add(-3 * time.Hour), DBOK: true}}
	s := &Server{Window: f, Now: func() time.Time { return cur }}
	code, d := getWindow(t, s, "range=6h")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if d.Start != windowStart(now, metricsRanges["6h"]).UnixMilli() || f.gotFrom.UnixMilli() != d.Start || !f.gotTo.Equal(now) {
		t.Fatalf("window %d..%v", d.Start, f.gotTo)
	}
	// Figures only from the first slot on: 3 hours of the 6.
	if !d.Partial || d.Since != now.Add(-3*time.Hour).UnixMilli() || d.Totals.Expected != 180 || d.Totals.Minutes != 30 {
		t.Fatalf("%+v", d)
	}
	if d.Totals.Avail != 30.0/180 || d.Totals.MissingMin != 150 || d.Totals.Aircraft.Total != 15 || d.Totals.RangeM != 250e3 || d.Totals.Bands[0] != 5 {
		t.Fatalf("%+v", d.Totals)
	}
	// Cached for a minute (6h), not longer.
	cur = now.Add(30 * time.Second)
	getWindow(t, s, "range=6h")
	if f.calls != 1 {
		t.Fatalf("calls %d", f.calls)
	}
	cur = now.Add(61 * time.Second)
	getWindow(t, s, "range=6h")
	if f.calls != 2 {
		t.Fatalf("calls %d", f.calls)
	}
	// 7d: ten minutes.
	cur = now
	getWindow(t, s, "range=7d")
	cur = now.Add(9 * time.Minute)
	getWindow(t, s, "range=7d")
	if f.calls != 3 {
		t.Fatalf("calls %d", f.calls)
	}
	cur = now.Add(11 * time.Minute)
	getWindow(t, s, "range=7d")
	if f.calls != 4 {
		t.Fatalf("calls %d", f.calls)
	}
}

func TestReceptionWindowFullWindowAndBadRequests(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	f := &fakeWindow{res: store.WindowResult{Minutes: 50, Since: now.Add(-48 * time.Hour), DBOK: true}}
	s := &Server{Window: f, Now: func() time.Time { return now }}
	if _, d := getWindow(t, s, "range=1h"); d.Partial || d.Totals.Expected != 60 || d.Totals.Avail != 50.0/60 {
		t.Fatalf("%+v", d)
	}
	for _, q := range []string{"", "range=max", "range=90d", "range=2h"} {
		if code, _ := getWindow(t, s, q); code != http.StatusBadRequest {
			t.Errorf("%q: status %d", q, code)
		}
	}
	// Without any slot nothing is partial and nothing is expected.
	f.res = store.WindowResult{DBOK: true}
	s.winCache = windowCache{}
	if _, d := getWindow(t, s, "range=1h"); d.Since != 0 || d.Totals.Expected != 0 || d.Totals.Avail != 0 {
		t.Fatalf("%+v", d)
	}
	s.Window = nil
	if code, _ := getWindow(t, s, "range=1h"); code != http.StatusNotFound {
		t.Fatalf("status %d", code)
	}
}
