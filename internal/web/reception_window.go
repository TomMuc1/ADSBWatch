package web

import (
	"net/http"
	"sync"
	"time"

	"adsbwatch/internal/daily"
	"adsbwatch/internal/store"
)

// WindowSource reads the figures of the slots in a window without ever writing (store.Writer).
type WindowSource interface {
	ReadWindow(from, to time.Time) (store.WindowResult, error)
}

type windowTotalsDTO struct {
	Messages   int64                 `json:"messages"`
	Aircraft   aircraftDTO           `json:"aircraft"` // distinct over the window, exact
	PosADSB    int64                 `json:"pos_adsb"`
	PosMLAT    int64                 `json:"pos_mlat"`
	RangeM     float64               `json:"range_m"` // 0 = none
	RangeTS    int64                 `json:"range_ts,omitempty"`
	Minutes    int                   `json:"minutes"`  // minutes with messages
	Expected   int                   `json:"expected"` // minutes of the window counted (from since on)
	Avail      float64               `json:"availability"`
	MissingMin int                   `json:"missing_minutes"`
	Bands      [daily.NumBands]int64 `json:"bands"`
}

type windowDTO struct {
	Range   string          `json:"range"`
	Start   int64           `json:"start"`           // UTC ms, the first step of the graphs begins here
	End     int64           `json:"end"`             // UTC ms
	Since   int64           `json:"since,omitempty"` // UTC ms of the first slot with figures at all
	Partial bool            `json:"partial"`         // since is after start: figures only from since on
	Zone    string          `json:"zone"`
	Totals  windowTotalsDTO `json:"totals"`
	DBOK    bool            `json:"db_ok"`
}

// windowCache keeps the answers per range: a minute for the short ranges, ten for 7d and 30d.
type windowCache struct {
	mu sync.Mutex
	m  map[string]windowCacheEntry
}

type windowCacheEntry struct {
	at  time.Time
	out *windowDTO
}

func windowCacheAge(rng string) time.Duration {
	if rng == "7d" || rng == "30d" {
		return 10 * time.Minute
	}
	return time.Minute
}

// receptionWindow serves GET /api/reception/window?range=1h|6h|24h|7d|30d: the figures of
// exactly the time the graphs of that range show.
func (s *Server) receptionWindow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Window == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	name := r.URL.Query().Get("range")
	rg, ok := metricsRanges[name]
	if !ok || rg.span == 0 {
		http.Error(w, "unknown range", http.StatusBadRequest)
		return
	}
	now := s.now()
	key := name + "|" + s.location().String()
	s.winCache.mu.Lock()
	if e, ok := s.winCache.m[key]; ok && now.Sub(e.at) < windowCacheAge(name) && !now.Before(e.at) {
		s.winCache.mu.Unlock()
		writeJSON(w, e.out)
		return
	}
	s.winCache.mu.Unlock()

	start := windowStart(now, rg)
	res, err := s.Window.ReadWindow(start, now)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	out := &windowDTO{Range: name, Start: start.UnixMilli(), End: now.UnixMilli(), Zone: s.location().String(), DBOK: res.DBOK}
	t := &out.Totals
	t.Messages, t.PosADSB, t.PosMLAT, t.Minutes = res.Messages, res.PosADSB, res.PosMLAT, res.Minutes
	t.Aircraft, t.RangeM, t.Bands = aircraftOf(res.Distinct), res.RangeM, res.Bands
	if !res.RangeTS.IsZero() {
		t.RangeTS = res.RangeTS.UnixMilli()
	}
	counted := start
	if !res.Since.IsZero() {
		out.Since = res.Since.UnixMilli()
		if res.Since.After(start) {
			out.Partial, counted = true, res.Since
		}
		if exp := int(now.Sub(counted) / time.Minute); exp > 0 {
			t.Expected = exp
			t.Avail = float64(res.Minutes) / float64(exp)
			if t.Avail > 1 {
				t.Avail = 1
			}
			if t.MissingMin = exp - res.Minutes; t.MissingMin < 0 {
				t.MissingMin = 0
			}
		}
	}
	s.winCache.mu.Lock()
	if s.winCache.m == nil {
		s.winCache.m = map[string]windowCacheEntry{}
	}
	s.winCache.m[key] = windowCacheEntry{now, out}
	s.winCache.mu.Unlock()
	writeJSON(w, out)
}
