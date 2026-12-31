package web

import (
	"net/http"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/query"
)

// receptionQuery parses the range of /api/reception and /api/metrics/directions: like
// /api/metrics, but a sliding range begins at now minus the span, rounded down only to the
// graph step (no Series here that would do it).
func (s *Server) receptionQuery(w http.ResponseWriter, r *http.Request) (metricsQuery, bool) {
	if s.Query == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return metricsQuery{}, false
	}
	var cs time.Time
	if r.URL.Query().Get("range") == "max" {
		c, err := s.Query.Src.CountStart()
		if err != nil {
			s.dbFail(w, r, err)
			return metricsQuery{}, false
		}
		if c != 0 {
			cs = time.Unix(c, 0)
		}
	}
	m, err := parseMetricsQuery(r.URL.Query(), s.now(), s.location(), cs)
	if err != nil {
		http.Error(w, s.msg(r, err), http.StatusBadRequest)
		return m, false
	}
	if !m.window && m.span > 0 && m.step > 0 {
		st := int64(time.Duration(m.step) / time.Second)
		m.r.From = time.Unix(m.r.From.Unix()-mod64(m.r.From.Unix(), st), 0)
	}
	return m, true
}

func mod64(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

type directionsDTO struct {
	Max          []*float64 `json:"max"`     // m, the farthest 10 km bin per direction (upper edge)
	Typical      []*float64 `json:"typical"` // m, the median distance per direction
	PartialSince *int64     `json:"partial_since,omitempty"`
	DBOK         bool       `json:"db_ok"`
}

// directionsAPI serves GET /api/metrics/directions?range=24h (or from=&to=).
func (s *Server) directionsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	m, ok := s.receptionQuery(w, r)
	if !ok {
		return
	}
	d, err := s.Query.Directions(m.r)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	out := directionsDTO{Max: make([]*float64, figures.Sectors), Typical: make([]*float64, figures.Sectors), DBOK: d.DBOK,
		PartialSince: msOrNil(d.PartialSince)}
	for i := 0; i < figures.Sectors; i++ {
		if d.MaxM[i] > 0 {
			out.Max[i] = jsonFloat(d.MaxM[i])
		}
		if d.MedM[i] > 0 {
			out.Typical[i] = jsonFloat(d.MedM[i])
		}
	}
	writeJSON(w, out)
}

func msOrNil(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}
	ms := t.UnixMilli()
	return &ms
}

type aircraftDTO struct {
	ADSB  int    `json:"adsb"`
	MLAT  int    `json:"mlat"`
	NoPos int    `json:"nopos"`
	Total int    `json:"total"`
	Pct   [3]int `json:"pct"` // shares of adsb, mlat, nopos in whole per cent, adding up to 100
}

// receptionDTO is one row of the table (a day) or the totals.
type receptionDTO struct {
	Date      string      `json:"date,omitempty"` // YYYY-MM-DD of the zone (days)
	From      int64       `json:"from"`           // UTC ms; for the first day the start of the range
	Cut       bool        `json:"cut,omitempty"`  // the first day begins after midnight (the range does)
	Today     bool        `json:"today,omitempty"`
	Messages  int64       `json:"messages"`
	Aircraft  aircraftDTO `json:"aircraft"` // distinct
	New       int         `json:"new"`      // first heard in the range on this day (the sum is Aircraft.Total)
	PosADSB   int64       `json:"pos_adsb"`
	PosMLAT   int64       `json:"pos_mlat"`
	PosNoDist int64       `json:"pos_no_dist"` // ADS-B positions without a checked distance
	RangeM    float64     `json:"range_m"`     // 0 = none
	RangeTS   int64       `json:"range_ts,omitempty"`
	Minutes   int64       `json:"minutes"`  // minutes with messages
	Expected  int64       `json:"expected"` // minutes counted
	Missing   int64       `json:"missing_minutes"`
	Avail     float64     `json:"availability"` // per cent, query.Figures.AvailPct
	Bands     []int64     `json:"bands"`
	BandPct   []int       `json:"band_pct"`
}

func receptionRow(f query.Figures, loc *time.Location) receptionDTO {
	d := receptionDTO{From: f.From.UnixMilli(), Cut: f.Cut, Messages: f.Messages, New: f.New,
		Aircraft: aircraftDTO{f.Aircraft.ADSB, f.Aircraft.MLAT, f.Aircraft.NoPos, f.Aircraft.Total, f.Aircraft.Pct},
		PosADSB:  f.PosADSB, PosMLAT: f.PosMLAT, PosNoDist: f.PosNoDist, RangeM: f.RangeMaxM,
		Minutes: f.Minutes, Expected: f.Expected, Missing: f.Missing, Avail: f.AvailPct(),
		Bands: f.Bands[:], BandPct: f.BandPct[:]}
	if !f.RangeMaxAt.IsZero() {
		d.RangeTS = f.RangeMaxAt.UnixMilli()
	}
	return d
}

type receptionTotalsDTO struct {
	receptionDTO
	Days       int     `json:"days"`     // rows of the table
	AvgDays    int     `json:"avg_days"` // whole days the averages are made of
	AvgMsgs    float64 `json:"avg_messages"`
	AvgAC      float64 `json:"avg_aircraft"`
	AvgPosADSB float64 `json:"avg_pos_adsb"`
	AvgPosMLAT float64 `json:"avg_pos_mlat"`
}

type receptionResponse struct {
	Range        string             `json:"range,omitempty"`
	Start        int64              `json:"start"` // UTC ms
	End          int64              `json:"end"`
	CountStart   *int64             `json:"count_start,omitempty"`
	Partial      bool               `json:"partial"` // counting began after start: figures only from count_start on
	PartialSince *int64             `json:"partial_since,omitempty"`
	Zone         string             `json:"zone"`
	Totals       receptionTotalsDTO `json:"totals"`
	Days         []receptionDTO     `json:"days,omitempty"` // for 7d, 30d, max and chosen days
	Worse        *worseDTO          `json:"worse,omitempty"`
	DBOK         bool               `json:"db_ok"`
}

// worseDTO says that the reception is worse than usual, whatever period is shown.
type worseDTO struct {
	Since int64  `json:"since"` // UTC ms, roughly
	Range int    `json:"range"` // per cent less than usual
	PerAc int    `json:"per_ac"`
	Mark  string `json:"mark,omitempty"` // the last mark before
}

// receptionAPI serves GET /api/reception?range=1h|6h|24h|7d|30d|max or ?from=&to=.
func (s *Server) receptionAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	m, ok := s.receptionQuery(w, r)
	if !ok {
		return
	}
	rec, err := s.Query.Reception(m.r)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	loc := s.location()
	now := s.now()
	out := receptionResponse{Range: r.URL.Query().Get("range"), Start: m.r.From.UnixMilli(), End: m.r.To.UnixMilli(),
		Partial: rec.Partial && (m.window || m.span > 0), PartialSince: msOrNil(rec.PartialSince), CountStart: msOrNil(rec.CountStart),
		Zone: loc.String(), DBOK: rec.DBOK}
	if out.End > now.UnixMilli() {
		out.End = now.UnixMilli()
	}
	if s.BackupState != nil && s.Config != nil && s.Config.Get().Alarm.Reception {
		if w := s.BackupState.Load().Worse; w.Since != 0 {
			out.Worse = &worseDTO{w.Since, w.RangeLess, w.PerAcLess, s.tr(r, w.Mark)}
		}
	}
	t := receptionRow(rec.Total, loc)
	t.From = out.Start
	out.Totals = receptionTotalsDTO{receptionDTO: t, AvgDays: rec.AvgDays, AvgMsgs: rec.Avg.Messages,
		AvgAC: rec.Avg.Aircraft, AvgPosADSB: rec.Avg.PosADSB, AvgPosMLAT: rec.Avg.PosMLAT}
	if m.window || m.span == 0 || m.span >= 7*24*time.Hour {
		for _, f := range rec.Days {
			d := receptionRow(f, loc)
			l := f.From.In(loc)
			d.Date = l.Format("2006-01-02")
			d.Today = clock.AddDays(l, 1, loc).After(now)
			out.Days = append(out.Days, d)
		}
		out.Totals.Days = len(out.Days)
	}
	writeJSON(w, out)
}
