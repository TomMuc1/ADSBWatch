package web

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"adsbwatch/internal/daily"
	"adsbwatch/internal/store"
)

type fakeDays struct {
	res          store.DaysResult
	err          error
	gotFrom, got string
}

func (f *fakeDays) ReadDays(from, to string) (store.DaysResult, error) {
	f.gotFrom, f.got = from, to
	return f.res, f.err
}

func day(date string, msgs int64, minutes int, adsb, mlat, none int, rng float64) daily.Day {
	d := daily.Day{Date: date, Messages: msgs, Minutes: minutes, PosADSB: int64(adsb) * 100, PosMLAT: int64(mlat) * 10, RangeM: rng}
	d.Aircraft = [daily.Groups]int{none, mlat, adsb}
	d.Bands = [daily.NumBands]int64{10, 5, 3, 2, 1, 0}
	return d
}

func getDays(t *testing.T, s *Server, query string) (int, daysDTO) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/reception/days?"+query, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	var d daysDTO
	if res.Code == http.StatusOK {
		if err := json.Unmarshal(res.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
	}
	return res.Code, d
}

func TestReceptionDaysTotalsAndToday(t *testing.T) {
	t.Setenv("TZ", "Europe/Berlin")
	loc, _ := time.LoadLocation("Europe/Berlin")
	f := &fakeDays{res: store.DaysResult{
		Days: []daily.Day{
			day("2026-12-08", 1000, 1440, 100, 10, 20, 300e3),
			// 2026-12-09: the service was off, no row
			day("2026-12-10", 3000, 720, 120, 12, 30, 350e3),
			day("2026-12-11", 500, 360, 50, 5, 10, 200e3),
		},
		Distinct: [daily.Groups]int{40, 15, 180},
		Since:    "2026-12-08", DBOK: true,
	}}
	s := &Server{Days: f, Now: func() time.Time { return time.Date(2026, 12, 11, 12, 0, 30, 0, loc) }}
	code, d := getDays(t, s, "from=2026-12-01&to=2026-12-20")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if f.gotFrom != "2026-12-01" || f.got != "2026-12-11" || d.To != "2026-12-11" {
		t.Fatalf("range read %s..%s, shown to %s", f.gotFrom, f.got, d.To)
	}
	if len(d.Days) != 3 || !d.Days[2].Today || d.Days[0].Today || d.Days[2].Expected != 720 {
		t.Fatalf("days %+v", d.Days)
	}
	tt := d.Totals
	if tt.Days != 3 || tt.Messages != 4500 || tt.Aircraft.Total != 235 || tt.Aircraft.ADSB != 180 {
		t.Fatalf("totals %+v", tt)
	}
	// Averages without today: two complete days.
	if tt.AvgDays != 2 || tt.AvgMsgs != 2000 || tt.AvgAC != 146 {
		t.Fatalf("averages %+v", tt)
	}
	if tt.RangeM != 350e3 || tt.RangeDate != "2026-12-10" {
		t.Fatalf("range %v on %s", tt.RangeM, tt.RangeDate)
	}
	// Minutes: 08th 1440, 09th 1440 (missing), 10th 1440, 11th until 12:00 = 720; with data 1440+720+360.
	if want := 2520.0 / 5040.0; math.Abs(tt.Avail-want) > 1e-9 || tt.MissingMin != 2520 {
		t.Fatalf("availability %v, missing %d", tt.Avail, tt.MissingMin)
	}
	if tt.Bands[0] != 30 {
		t.Fatalf("bands %v", tt.Bands)
	}
}

func TestReceptionDaysOnlyToday(t *testing.T) {
	t.Setenv("TZ", "UTC")
	f := &fakeDays{res: store.DaysResult{Days: []daily.Day{day("2026-12-11", 500, 30, 5, 0, 1, 0)}, Since: "2026-12-11"}}
	s := &Server{Days: f, Now: func() time.Time { return time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC) }}
	_, d := getDays(t, s, "from=2026-12-11&to=2026-12-11")
	if d.Totals.AvgDays != 1 || d.Totals.AvgMsgs != 500 || d.Days[0].Expected != 60 {
		t.Fatalf("%+v", d)
	}
	if d.Days[0].Avail != 0.5 {
		t.Fatalf("availability %v", d.Days[0].Avail)
	}
}

func TestReceptionDaysDSTDayLength(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	if m, today := dayMinutes("2026-03-29", time.Date(2026, 12, 1, 0, 0, 0, 0, loc), loc); m != 1380 || today {
		t.Fatalf("spring: %d", m)
	}
	if m, _ := dayMinutes("2026-10-25", time.Date(2026, 12, 1, 0, 0, 0, 0, loc), loc); m != 1500 {
		t.Fatalf("autumn: %d", m)
	}
}

func TestReceptionDaysFutureAndEmpty(t *testing.T) {
	t.Setenv("TZ", "UTC")
	f := &fakeDays{}
	s := &Server{Days: f, Now: func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }}
	code, d := getDays(t, s, "from=2026-12-12&to=2026-12-20")
	if code != 200 || len(d.Days) != 0 || f.got != "" {
		t.Fatalf("future: %d %+v (read %q)", code, d, f.got)
	}
	code, d = getDays(t, s, "from=2026-12-01&to=2026-12-11")
	if code != 200 || len(d.Days) != 0 || d.Totals.Avail != 0 || d.Totals.AvgDays != 0 {
		t.Fatalf("empty: %d %+v", code, d)
	}
}

func TestReceptionDaysBadInput(t *testing.T) {
	t.Setenv("TZ", "UTC")
	s := &Server{Days: &fakeDays{}, Now: func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }}
	for _, q := range []string{"", "from=2026-12-01", "from=x&to=y", "from=2026-12-05&to=2026-12-01",
		"from=2025-01-01&to=2026-12-11", "from=2026-12-1&to=2026-12-11"} {
		if code, _ := getDays(t, s, q); code != 400 {
			t.Errorf("%q: status %d", q, code)
		}
	}
	// Exactly 400 days is fine.
	if code, _ := getDays(t, s, "from=2025-11-07&to=2026-12-11"); code != 200 {
		t.Errorf("400 days: status %d", code)
	}
	if code, _ := getDays(t, s, "from=2025-11-06&to=2026-12-11"); code != 400 {
		t.Errorf("401 days: status %d", code)
	}
	if code, _ := getDays(t, &Server{}, "from=2026-12-01&to=2026-12-11"); code != 404 {
		t.Errorf("no source: status %d", code)
	}
}
