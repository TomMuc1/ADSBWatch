package web

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/metrics"
)

// MetricsSource reads the reception values without ever writing (store.Writer).
type MetricsSource interface {
	ReadMetrics(res, from, to int64, fn func(ts int64, v *metrics.Values)) (dbOK bool, err error)
	OldestMetric(to int64) (ts int64, found bool, err error)
}

const (
	dayStep  = 24 * time.Hour     // calendar days of the time zone, 23 to 25 hours long
	weekStep = 7 * 24 * time.Hour // calendar weeks, Monday to Sunday

	weeksFrom   = 2     // years of data from which "max" shows weeks
	longestRef  = "24h" // ref7 is for this range and shorter ones
	refDays     = 7     // days the reference line is made of
	lastMaxAge  = 3 * time.Minute
	recentAge   = 5 * time.Minute // a value this young is still delivered
	refRes      = int64(300)      // resolution of the reference values, s
	minuteRes   = int64(60)
	hourRes     = int64(3600)
	millisInDay = int64(24 * 60 * 60 * 1000)
)

type metricsRange struct {
	span time.Duration // 0 = everything
	step time.Duration
	res  int64 // resolution read from the store, s
}

var metricsRanges = map[string]metricsRange{
	"1h":  {time.Hour, time.Minute, minuteRes},
	"6h":  {6 * time.Hour, time.Minute, minuteRes},
	"24h": {24 * time.Hour, 2 * time.Minute, minuteRes},
	"7d":  {7 * 24 * time.Hour, 15 * time.Minute, refRes},
	"30d": {30 * 24 * time.Hour, time.Hour, refRes},
	"90d": {90 * 24 * time.Hour, 3 * time.Hour, hourRes},
	"1y":  {365 * 24 * time.Hour, dayStep, hourRes},
	"max": {0, dayStep, hourRes},
}

// stepStart returns the start of the display step containing t.
func stepStart(t time.Time, step time.Duration, loc *time.Location) time.Time {
	if step < dayStep {
		return time.UnixMilli(t.UnixMilli() - t.UnixMilli()%step.Milliseconds())
	}
	l := t.In(loc)
	d := l.Day()
	if step == weekStep {
		d -= (int(l.Weekday()) + 6) % 7 // back to Monday
	}
	return time.Date(l.Year(), l.Month(), d, 0, 0, 0, 0, loc)
}

func nextStep(t time.Time, step time.Duration, loc *time.Location) time.Time {
	switch step {
	case dayStep:
		return t.In(loc).AddDate(0, 0, 1)
	case weekStep:
		return t.In(loc).AddDate(0, 0, 7)
	}
	return t.Add(step)
}

// stepStarts lists the starts (UTC ms) of all steps from the one containing first
// to the one containing now.
func stepStarts(first, now time.Time, step time.Duration, loc *time.Location) []int64 {
	var out []int64
	for t := stepStart(first, step, loc); !t.After(now); t = nextStep(t, step, loc) {
		out = append(out, t.UnixMilli())
	}
	return out
}

// firstShown returns a time within the oldest step of a range ending now.
func (r metricsRange) firstShown(now time.Time, loc *time.Location) time.Time {
	if r.step >= dayStep {
		return stepStart(now, r.step, loc).In(loc).AddDate(0, 0, 1-int(r.span/dayStep))
	}
	return stepStart(now, r.step, loc).Add(r.step - r.span)
}

// jsonValue returns f for JSON with the digits of a float32, nil if there is none.
func jsonValue(f float32) *float64 {
	if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
		return nil
	}
	v, _ := strconv.ParseFloat(strconv.FormatFloat(float64(f), 'g', -1, 32), 64)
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

func (s *seriesDTO) set(i int, v metrics.Value) {
	s.Avg[i], s.Min[i], s.Max[i] = jsonValue(v.Avg), jsonValue(v.Min), jsonValue(v.Max)
}

type metricsDTO struct {
	T      []int64               `json:"t"`
	StepS  int64                 `json:"step_s"`
	Series map[string]*seriesDTO `json:"series"`
	Last   map[string]*float64   `json:"last"`
	Recent map[string]bool       `json:"recent"` // keys with a value in the last 5 minutes
	Ref    *seriesDTO            `json:"ref,omitempty"`
	DBOK   bool                  `json:"db_ok"`
}

// metricsAPI serves GET /api/metrics?range=24h&keys=msgs,aircraft[&ref7=msgs].
func (s *Server) metricsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Metrics == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	q := r.URL.Query()
	name := q.Get("range")
	rg, ok := metricsRanges[name]
	if !ok {
		http.Error(w, "unknown range", http.StatusBadRequest)
		return
	}
	var keys []metrics.Key
	for _, n := range strings.Split(q.Get("keys"), ",") {
		k, ok := metrics.KeyByName(n)
		if !ok {
			http.Error(w, "unknown key", http.StatusBadRequest)
			return
		}
		keys = append(keys, k)
	}
	ref := metrics.Key(-1)
	if n := q.Get("ref7"); n != "" {
		k, ok := metrics.KeyByName(n)
		if !ok {
			http.Error(w, "unknown key", http.StatusBadRequest)
			return
		}
		if rg.span == 0 || rg.span > metricsRanges[longestRef].span {
			http.Error(w, "ref7 needs a range of at most "+longestRef, http.StatusBadRequest)
			return
		}
		ref = k
	}
	out, err := s.readSeries(rg, keys, ref, s.now())
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) readSeries(rg metricsRange, keys []metrics.Key, ref metrics.Key, now time.Time) (*metricsDTO, error) {
	to := now.UnixMilli()
	step := rg.step
	loc := s.location()
	var first time.Time
	if rg.span > 0 {
		first = rg.firstShown(now, loc)
	} else {
		ts, found, err := s.Metrics.OldestMetric(to)
		if err != nil {
			return nil, err
		}
		// At least as wide as "1y", further back if there are older values.
		first = metricsRanges["1y"].firstShown(now, loc)
		if oldest := time.UnixMilli(ts); found && oldest.Before(first) {
			first = oldest
			if !oldest.After(now.AddDate(-weeksFrom, 0, 0)) {
				step = weekStep
			}
		}
	}
	starts := stepStarts(first, now, step, loc)

	merged := make([]*metrics.Merger, len(starts))
	dbOK, err := s.Metrics.ReadMetrics(rg.res, starts[0], to, func(ts int64, v *metrics.Values) {
		i := sort.Search(len(starts), func(i int) bool { return starts[i] > ts }) - 1
		if i < 0 {
			return
		}
		if merged[i] == nil {
			merged[i] = &metrics.Merger{}
		}
		merged[i].Add(v)
	})
	if err != nil {
		return nil, err
	}
	out := &metricsDTO{T: starts, StepS: int64(step / time.Second), Series: map[string]*seriesDTO{},
		Last: map[string]*float64{}, DBOK: dbOK}
	for _, k := range keys {
		out.Series[k.String()] = newSeries(len(starts))
	}
	for i, m := range merged {
		if m == nil {
			continue
		}
		v := m.Values()
		for _, k := range keys {
			out.Series[k.String()].set(i, v[k])
		}
	}

	last, err := s.lastMinute(now)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		out.Last[k.String()] = jsonValue(last[k].Avg)
	}
	if out.Recent, err = s.recent(keys, now); err != nil {
		return nil, err
	}
	if ref >= 0 {
		if out.Ref, err = s.reference(ref, starts, to); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// directionsDTO holds per direction sector (see metrics.Sector) the largest range
// and the mean of the minute maxima in m, null without a value.
type directionsDTO struct {
	Max     []*float64 `json:"max"`
	Typical []*float64 `json:"typical"`
}

// directionsAPI serves GET /api/metrics/directions?range=24h. The values are
// combined here so that the browser does not need a series per direction.
func (s *Server) directionsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Metrics == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	rg, ok := metricsRanges[r.URL.Query().Get("range")]
	if !ok {
		http.Error(w, "unknown range", http.StatusBadRequest)
		return
	}
	now, loc := s.now(), s.location()
	from := int64(0) // everything
	if rg.span > 0 {
		from = stepStart(rg.firstShown(now, loc), rg.step, loc).UnixMilli()
	}
	var all metrics.Merger
	if _, err := s.Metrics.ReadMetrics(rg.res, from, now.UnixMilli(), func(_ int64, v *metrics.Values) {
		all.Add(v)
	}); err != nil {
		s.dbFail(w, r, err)
		return
	}
	v := all.Values()
	out := directionsDTO{make([]*float64, metrics.Sectors), make([]*float64, metrics.Sectors)}
	for i := 0; i < metrics.Sectors; i++ {
		x := v[int(metrics.RangeDir)+i]
		out.Max[i], out.Typical[i] = jsonValue(x.Max), jsonValue(x.Avg)
	}
	writeJSON(w, out)
}

// lastMinute returns the newest complete minute if it ended at most 3 minutes ago.
func (s *Server) lastMinute(now time.Time) (metrics.Values, error) {
	best, newest := metrics.NoValues(), int64(-1)
	ended := now.Add(-time.Minute).UnixMilli() // the latest start of a complete minute
	_, err := s.Metrics.ReadMetrics(minuteRes, ended-lastMaxAge.Milliseconds(), ended, func(ts int64, v *metrics.Values) {
		if ts > newest {
			best, newest = *v, ts
		}
	})
	return best, err
}

// recent returns the keys which had a value in one of the minutes of the last
// 5 minutes, whatever the range shown.
func (s *Server) recent(keys []metrics.Key, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	_, err := s.Metrics.ReadMetrics(minuteRes, now.Add(-recentAge).UnixMilli(), now.UnixMilli(), func(_ int64, v *metrics.Values) {
		for _, k := range keys {
			if v[k].OK() {
				out[k.String()] = true
			}
		}
	})
	return out, err
}

// reference returns for every step the values of key at the same time on the last
// 7 days (fixed steps of 24 hours), taken from the 5 minute values.
func (s *Server) reference(key metrics.Key, starts []int64, to int64) (*seriesDTO, error) {
	period := refRes * 1000
	from := starts[0] - refDays*millisInDay
	from -= from % period
	have := map[int64]metrics.Value{}
	_, err := s.Metrics.ReadMetrics(refRes, from, to, func(ts int64, v *metrics.Values) {
		if v[key].OK() {
			have[ts] = v[key]
		}
	})
	if err != nil {
		return nil, err
	}
	out := newSeries(len(starts))
	for i, t := range starts {
		var sum float64
		var n int
		ref := metrics.NoValue()
		for d := int64(1); d <= refDays; d++ {
			at := t - d*millisInDay
			v, ok := have[at-at%period]
			if !ok {
				continue
			}
			if n == 0 || v.Min < ref.Min {
				ref.Min = v.Min
			}
			if n == 0 || v.Max > ref.Max {
				ref.Max = v.Max
			}
			sum += float64(v.Avg)
			n++
		}
		if n > 0 {
			ref.Avg = float32(sum / float64(n))
			out.set(i, ref)
		}
	}
	return out, nil
}
