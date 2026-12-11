package web

import (
	"net/http"
	"time"

	"adsbwatch/internal/daily"
	"adsbwatch/internal/store"
)

// DaysSource reads the figures per calendar day without ever writing (store.Writer).
type DaysSource interface {
	ReadDays(from, to string) (store.DaysResult, error)
}

// maxDaysRange is the longest range /api/reception/days answers.
const maxDaysRange = 400

type aircraftDTO struct {
	ADSB  int `json:"adsb"`
	MLAT  int `json:"mlat"`
	NoPos int `json:"nopos"`
	Total int `json:"total"`
}

func aircraftOf(a [daily.Groups]int) aircraftDTO {
	return aircraftDTO{ADSB: a[daily.ADSB], MLAT: a[daily.MLAT], NoPos: a[daily.NoPos], Total: a[0] + a[1] + a[2]}
}

type dayDTO struct {
	Date     string                `json:"date"`
	Today    bool                  `json:"today,omitempty"` // the day is not over: figures so far
	Messages int64                 `json:"messages"`
	Aircraft aircraftDTO           `json:"aircraft"`
	PosADSB  int64                 `json:"pos_adsb"`
	PosMLAT  int64                 `json:"pos_mlat"`
	Minutes  int                   `json:"minutes"`  // minutes with messages
	Expected int                   `json:"expected"` // minutes of the day (so far, for today)
	Avail    float64               `json:"availability"`
	RangeM   float64               `json:"range_m"` // 0 = none
	Bands    [daily.NumBands]int64 `json:"bands"`
}

type daysTotalsDTO struct {
	Days       int                   `json:"days"`     // calendar days of the range with figures
	AvgDays    int                   `json:"avg_days"` // days the averages are made of (today only if nothing else)
	Messages   int64                 `json:"messages"`
	AvgMsgs    float64               `json:"avg_messages"`
	Aircraft   aircraftDTO           `json:"aircraft"` // distinct over the range, exact
	AvgAC      float64               `json:"avg_aircraft"`
	PosADSB    int64                 `json:"pos_adsb"`
	PosMLAT    int64                 `json:"pos_mlat"`
	AvgPosADSB float64               `json:"avg_pos_adsb"`
	AvgPosMLAT float64               `json:"avg_pos_mlat"`
	RangeM     float64               `json:"range_m"`
	RangeDate  string                `json:"range_date,omitempty"`
	Avail      float64               `json:"availability"`
	MissingMin int                   `json:"missing_minutes"` // minutes without messages, days without figures included
	Bands      [daily.NumBands]int64 `json:"bands"`
}

type daysDTO struct {
	From   string        `json:"from"`
	To     string        `json:"to"` // limited to today
	Zone   string        `json:"zone"`
	Since  string        `json:"since,omitempty"` // first day with figures
	Days   []dayDTO      `json:"days"`
	Totals daysTotalsDTO `json:"totals"`
	DBOK   bool          `json:"db_ok"`
}

// dayMinutes returns the minutes of the calendar day date in loc (1380 to 1500 around a
// change of the clock); for the day of now only the minutes until now.
func dayMinutes(date string, now time.Time, loc *time.Location) (minutes int, today bool) {
	start, err := time.ParseInLocation(daily.DateFormat, date, loc)
	if err != nil {
		return 0, false
	}
	next := start.AddDate(0, 0, 1)
	if !now.Before(start) && now.Before(next) {
		m := int(now.Sub(start) / time.Minute)
		if m < 1 {
			m = 1
		}
		return m, true
	}
	return int(next.Sub(start) / time.Minute), false
}

// receptionDays serves GET /api/reception/days?from=YYYY-MM-DD&to=YYYY-MM-DD: the figures
// of the calendar days of the time zone of the settings.
func (s *Server) receptionDays(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Days == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	loc := s.location()
	now := s.now().In(loc)
	q := r.URL.Query()
	from, err1 := time.ParseInLocation(daily.DateFormat, q.Get("from"), loc)
	to, err2 := time.ParseInLocation(daily.DateFormat, q.Get("to"), loc)
	if err1 != nil || err2 != nil || to.Before(from) {
		http.Error(w, "from and to must be dates (YYYY-MM-DD), from not after to", http.StatusBadRequest)
		return
	}
	if to.AddDate(0, 0, -(maxDaysRange - 1)).After(from) {
		http.Error(w, "at most 400 days", http.StatusBadRequest)
		return
	}
	todayStr := now.Format(daily.DateFormat)
	toStr := to.Format(daily.DateFormat)
	if toStr > todayStr {
		toStr = todayStr
	}
	out := &daysDTO{From: from.Format(daily.DateFormat), To: toStr, Zone: loc.String(), Days: []dayDTO{}}
	if out.From > toStr { // the whole range is in the future
		writeJSON(w, out)
		return
	}
	res, err := s.Days.ReadDays(out.From, toStr)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	out.Since, out.DBOK = res.Since, res.DBOK

	t := &out.Totals
	t.Aircraft = aircraftOf(res.Distinct)
	var avgDays []dayDTO
	for _, d := range res.Days {
		exp, today := dayMinutes(d.Date, now, loc)
		dd := dayDTO{Date: d.Date, Today: today, Messages: d.Messages, Aircraft: aircraftOf(d.Aircraft),
			PosADSB: d.PosADSB, PosMLAT: d.PosMLAT, Minutes: d.Minutes, Expected: exp, RangeM: d.RangeM, Bands: d.Bands}
		dd.Avail = float64(d.Minutes) / float64(exp)
		if dd.Avail > 1 {
			dd.Avail = 1
		}
		out.Days = append(out.Days, dd)
		t.Days++
		t.Messages += d.Messages
		t.PosADSB += d.PosADSB
		t.PosMLAT += d.PosMLAT
		for i, b := range d.Bands {
			t.Bands[i] += b
		}
		if d.RangeM > t.RangeM {
			t.RangeM, t.RangeDate = d.RangeM, d.Date
		}
		if !today {
			avgDays = append(avgDays, dd)
		}
	}
	if len(avgDays) == 0 {
		avgDays = out.Days
	}
	for _, d := range avgDays {
		t.AvgMsgs += float64(d.Messages)
		t.AvgAC += float64(d.Aircraft.Total)
		t.AvgPosADSB += float64(d.PosADSB)
		t.AvgPosMLAT += float64(d.PosMLAT)
	}
	if n := float64(len(avgDays)); n > 0 {
		t.AvgDays = len(avgDays)
		t.AvgMsgs, t.AvgAC, t.AvgPosADSB, t.AvgPosMLAT = t.AvgMsgs/n, t.AvgAC/n, t.AvgPosADSB/n, t.AvgPosMLAT/n
	}

	// Availability over every day from the first one with figures: a day the service was
	// off counts as missing time. Before the first day nothing was counted.
	first := out.From
	if res.Since != "" && res.Since > first {
		first = res.Since
	}
	if res.Since != "" {
		have := 0
		for _, d := range out.Days {
			have += d.Minutes
		}
		expected := 0
		for d, _ := time.ParseInLocation(daily.DateFormat, first, loc); d.Format(daily.DateFormat) <= toStr; d = d.AddDate(0, 0, 1) {
			m, _ := dayMinutes(d.Format(daily.DateFormat), now, loc)
			expected += m
		}
		if expected > 0 {
			t.Avail = float64(have) / float64(expected)
			if t.Avail > 1 {
				t.Avail = 1
			}
			t.MissingMin = expected - have
			if t.MissingMin < 0 {
				t.MissingMin = 0
			}
		}
	}
	writeJSON(w, out)
}
