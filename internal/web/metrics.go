package web

import (
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/count"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/poller"
)

const (
	maxWindowDays = 400
	longestRef    = 24 * time.Hour // ref7 is for this range and shorter ones
	weeksFrom     = 2              // years of data from which "max" shows weeks
)

// metricsRange is a range of the buttons; span 0 = everything.
type metricsRange struct {
	span time.Duration
	step query.Step
}

var metricsRanges = map[string]metricsRange{
	"1h":  {time.Hour, query.Step(time.Minute)},
	"6h":  {6 * time.Hour, query.Step(time.Minute)},
	"24h": {24 * time.Hour, query.Step(2 * time.Minute)},
	"7d":  {7 * 24 * time.Hour, query.Step(15 * time.Minute)},
	"30d": {30 * 24 * time.Hour, query.Step(time.Hour)},
	"max": {0, query.StepDay},
}

// metricsQuery is a parsed range or window of days.
type metricsQuery struct {
	r      query.Range
	step   query.Step
	window bool // from and to given
	span   time.Duration
	hourly bool // the minute rows are gone: hourly values at best
}

// stepSecs is the nominal length of a step in seconds (days and weeks 24 h and 7 × 24 h).
func stepSecs(s query.Step) int64 {
	switch s {
	case query.StepDay:
		return 86400
	case query.StepWeek:
		return 7 * 86400
	}
	return int64(time.Duration(s) / time.Second)
}

// badQuery is about a request that our pages never make.
func badQuery(what string) error { return i18n.E("err.web.bad_input_detail", "error", what) }

// parseDay returns the start of the day s (YYYY-MM-DD) in loc.
func parseDay(s string, loc *time.Location) (time.Time, error) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return t, err
	}
	return clock.DayStart(t.Year(), t.Month(), t.Day(), loc), nil
}

// parseMetricsQuery reads range or from/to (YYYY-MM-DD) of q. cs is the start of counting
// (zero = unknown), used by "max". The error is for the user (i18n.E).
func parseMetricsQuery(q url.Values, now time.Time, loc *time.Location, cs time.Time) (m metricsQuery, err error) {
	m.r.Loc = loc
	if q.Get("from") != "" || q.Get("to") != "" {
		if q.Get("range") != "" || q.Get("ref7") != "" {
			return m, badQuery("from and to do not go with range or ref7")
		}
		from, err1 := parseDay(q.Get("from"), loc)
		to, err2 := parseDay(q.Get("to"), loc)
		if err1 != nil || err2 != nil || to.Before(from) {
			return m, i18n.E("err.metrics.dates")
		}
		if clock.AddDays(to, -(maxWindowDays - 1), loc).After(from) {
			return m, i18n.E("err.metrics.too_long", "n", maxWindowDays)
		}
		end := clock.AddDays(to, 1, loc)
		if end.After(now) {
			end = now
		}
		if !from.Before(end) {
			return m, i18n.E("err.metrics.future")
		}
		m.window, m.r.From, m.r.To = true, from, end
		m.hourly = now.Sub(from) > figures.KeepMinutes
		switch span := end.Sub(from); {
		case span <= 25*time.Hour:
			m.step = query.Step(2 * time.Minute)
		case span <= 7*24*time.Hour+time.Hour:
			m.step = query.Step(15 * time.Minute)
		case span <= 30*24*time.Hour+time.Hour:
			m.step = query.Step(time.Hour)
		default:
			m.step = query.StepDay
		}
		if m.hourly && m.step >= 0 && time.Duration(m.step) < time.Hour {
			m.step = query.Step(time.Hour)
		}
		return m, nil
	}
	rg, ok := metricsRanges[q.Get("range")]
	if !ok {
		return m, badQuery("unknown range")
	}
	m.step, m.span, m.r.To = rg.step, rg.span, now
	if rg.span > 0 {
		m.r.From = now.Add(-rg.span)
	} else {
		m.r.From = now.AddDate(-1, 0, 0) // without a start of counting: a year
		if !cs.IsZero() {                // from midnight on: the row of a day converted from 1.x begins there
			m.r.From = clock.DayOf(cs, loc)
		}
		if now.Sub(m.r.From) >= weeksFrom*365*24*time.Hour {
			m.step = query.StepWeek
		}
	}
	m.hourly = now.Sub(m.r.From) > figures.KeepMinutes
	return m, nil
}

// jsonFloat returns f rounded to 7 significant digits for JSON, nil if there is none.
func jsonFloat(f float64) *float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	v, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 7, 64), 64)
	return &v
}

type seriesDTO struct {
	Avg []*float64 `json:"avg"`
	Min []*float64 `json:"min"`
	Max []*float64 `json:"max"`
}

func newSeries(n int) *seriesDTO {
	return &seriesDTO{make([]*float64, n), make([]*float64, n), make([]*float64, n)}
}

func (s *seriesDTO) set(i int, v query.Value) {
	if v.N == 0 {
		return
	}
	s.Avg[i], s.Min[i], s.Max[i] = jsonFloat(v.Mean), jsonFloat(v.Min), jsonFloat(v.Max)
}

// summaryDTO is the lowest, the mean and the highest value of one key over the whole range.
type summaryDTO struct {
	Low  *float64 `json:"low"`
	Avg  *float64 `json:"avg"`
	High *float64 `json:"high"`
}

type metricsDTO struct {
	T            []int64                `json:"t"` // starts of the steps, UTC ms
	StepS        int64                  `json:"step_s"`
	Series       map[string]*seriesDTO  `json:"series"`
	Last         map[string]*float64    `json:"last"`
	Recent       map[string]bool        `json:"recent"`  // keys with a value in the last 5 minutes
	Summary      map[string]*summaryDTO `json:"summary"` // per key; missing for a key without any value
	Ref          *seriesDTO             `json:"ref,omitempty"`
	Hourly       bool                   `json:"hourly,omitempty"`        // older than the minute rows: hourly values
	PartialSince *int64                 `json:"partial_since,omitempty"` // UTC ms, see query.Head
	DBOK         bool                   `json:"db_ok"`
}

// metricsAPI serves GET /api/metrics?range=24h&keys=msgs,aircraft[&ref7=msgs] or
// ?from=2026-11-01&to=2026-11-07&keys=….
func (s *Server) metricsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Query == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	var keys []metrics.Key
	for _, n := range strings.Split(r.URL.Query().Get("keys"), ",") {
		k, ok := metrics.KeyByName(n)
		if !ok {
			http.Error(w, s.msg(r, badQuery("unknown key")), http.StatusBadRequest)
			return
		}
		keys = append(keys, k)
	}
	var cs time.Time
	if r.URL.Query().Get("range") == "max" {
		if c, err := s.Query.Src.CountStart(); err != nil {
			s.dbFail(w, r, err)
			return
		} else if c != 0 {
			cs = time.Unix(c, 0)
		}
	}
	now := s.now()
	m, err := parseMetricsQuery(r.URL.Query(), now, s.location(), cs)
	if err != nil {
		http.Error(w, s.msg(r, err), http.StatusBadRequest)
		return
	}
	ref, hasRef := metrics.Key(0), false
	if n := r.URL.Query().Get("ref7"); n != "" {
		k, ok := metrics.KeyByName(n)
		if !ok {
			http.Error(w, s.msg(r, badQuery("unknown key")), http.StatusBadRequest)
			return
		}
		if m.span == 0 || m.span > longestRef {
			http.Error(w, s.msg(r, badQuery("ref7 needs a range of at most 24h")), http.StatusBadRequest)
			return
		}
		ref, hasRef = k, true
	}
	out, err := s.readSeries(m, keys, ref, hasRef)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	writeJSON(w, out)
}

// minuteTime returns st.BackSince by the clock that gives the times of the minutes: that of the receiver, or that of
// this computer if the two are too far apart. The time since then is measured, so that setting the clock does not matter.
func minuteTime(st poller.Status, now time.Time) time.Time {
	back := now.Add(-now.Sub(st.BackSince))
	if st.ClockSkew.Abs().Seconds() <= count.TrustWithin {
		back = back.Add(st.ClockSkew)
	}
	return back
}

func (s *Server) readSeries(m metricsQuery, keys []metrics.Key, ref metrics.Key, hasRef bool) (*metricsDTO, error) {
	// Without the running minute: it would let the curves fall at their end. A step that has just begun has no point yet.
	if to := m.r.To.Truncate(time.Minute); to.After(m.r.From) && !m.r.To.Before(s.now().Add(-time.Minute)) {
		m.r.To = to
	}
	ser, err := s.Query.Series(m.r, m.step, query.Want{Keys: keys})
	if err != nil {
		return nil, err
	}
	n := len(ser.Points)
	out := &metricsDTO{T: make([]int64, n), StepS: stepSecs(m.step), Series: map[string]*seriesDTO{},
		Last: map[string]*float64{}, Summary: map[string]*summaryDTO{}, DBOK: ser.DBOK, Hourly: m.hourly}
	if !ser.PartialSince.IsZero() {
		ms := ser.PartialSince.UnixMilli()
		out.PartialSince = &ms
	}
	type acc struct {
		lo, hi, sum float64
		n           int64
	}
	accs := map[metrics.Key]*acc{}
	for _, k := range keys {
		out.Series[k.String()] = newSeries(n)
		accs[k] = &acc{}
	}
	for i, p := range ser.Points {
		out.T[i] = p.From.UnixMilli()
		for _, k := range keys {
			out.Series[k.String()].set(i, p.Shown(k))
			v := p.Vals[k]
			if v.N == 0 {
				continue
			}
			a := accs[k]
			if a.n == 0 || v.Min < a.lo {
				a.lo = v.Min
			}
			if a.n == 0 || v.Max > a.hi {
				a.hi = v.Max
			}
			a.sum += v.Mean * float64(v.N)
			a.n += v.N
		}
	}
	// lowest, mean (weighted by the values behind each step) and highest: the pages show them
	for _, k := range keys {
		if a := accs[k]; a.n > 0 {
			out.Summary[k.String()] = &summaryDTO{Low: jsonFloat(a.lo), Avg: jsonFloat(a.sum / float64(a.n)), High: jsonFloat(a.hi)}
		}
	}
	live, err := s.Query.Live(keys)
	if err != nil {
		return nil, err
	}
	if s.Poller != nil { // nothing old as current (SPEC 3): not while offline, and afterwards no minute from before
		if st := s.Poller.Status(); !st.Online || !st.BackSince.IsZero() && live.LastAt.Before(minuteTime(st, s.now())) {
			live.Last = nil
		}
	}
	out.Recent = map[string]bool{}
	for _, k := range keys {
		var last *float64
		if v, ok := live.Last[k]; ok {
			last = jsonFloat(v)
		}
		out.Last[k.String()] = last
		if live.Recent[k] {
			out.Recent[k.String()] = true
		}
	}
	if hasRef {
		vals, err := s.Query.Reference(m.r, m.step, ref)
		if err != nil {
			return nil, err
		}
		out.Ref = newSeries(n)
		for i := 0; i < n && i < len(vals); i++ {
			out.Ref.set(i, vals[i])
		}
	}
	return out, nil
}
