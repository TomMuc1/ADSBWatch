package web

import (
	"net/http"
	"os"
	"path/filepath"
	"time"

	"adsbwatch/internal/config"
	"adsbwatch/internal/store"
)

// dbInfo serves GET /api/db: file, size, last write, number of passes and first pass of the
// overflight database, and for the size limit the bytes in use, the growth per day (left out if
// unknown) and the room on the card.
func (s *Server) dbInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	path := s.Config.DBPath()
	disk := store.Disk(path)
	out := map[string]interface{}{"path": path, "size_bytes": disk.DBBytes, "ok": false}
	if disk.Error == "" {
		out["free_bytes"], out["total_bytes"] = disk.FreeBytes, disk.TotalBytes
	}
	if ms := lastWrite(path); ms > 0 {
		out["written_ms"] = ms
	}
	out["metrics"] = s.metricsInfo(r, store.MetricsPath(path))
	if s.DB != nil {
		if db, err := s.DB(); err == nil {
			if n, first, err := db.AllPasses(); err == nil {
				out["ok"], out["passes"], out["first_ts"] = true, n, first
				if used, err := db.Used(); err == nil {
					out["used_bytes"] = used
				}
				if first != nil {
					if g, err := db.Growth(s.now(), n, *first); err == nil && g > 0 {
						out["growth_bytes"] = g
					}
				}
			}
		}
	}
	writeJSON(w, out)
}

// limitCut returns the day (UTC, 2006-01-02) before which the size limit in c would delete all overflights
// if c changes the limit and the database is larger already, else "".
func (s *Server) limitCut(old, c config.Config) (string, error) {
	if c.Database.MaxGB == old.Database.MaxGB || c.Database.MaxGB == 0 || s.DB == nil {
		return "", nil
	}
	db, err := s.DB()
	if err != nil {
		return "", err
	}
	cut, err := db.LimitCut(c.Database.LimitBytes(), s.now())
	if err != nil || cut.IsZero() {
		return "", err
	}
	return cut.Format("2006-01-02"), nil
}

// limitQuestion is a question about a size limit: the overflights before that date would go.
type limitQuestion struct {
	gb     int
	before string
	at     time.Time
}

// limitAnswered reports whether before is the date of the last question about this limit. The yes counts for
// 10 minutes: the date moves meanwhile, and the question would come again.
func (s *Server) limitAnswered(gb int, before string) bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	q := s.limitAsked
	return before != "" && q.gb == gb && q.before == before && s.now().Sub(q.at) < 10*time.Minute
}

// metricsFile is the metrics.db part of /api/db. Values and events still waiting to be written
// are not counted.
type metricsFile struct {
	store.MetricsInfo
	Name      string `json:"name"`
	WrittenMS int64  `json:"written_ms,omitempty"`
}

func (s *Server) metricsInfo(r *http.Request, path string) metricsFile {
	m := metricsFile{MetricsInfo: store.InspectMetrics(path), Name: filepath.Base(path), WrittenMS: lastWrite(path)}
	m.Error = s.tr(r, m.Error)
	return m
}

// lastWrite is the newest change of the database file or its WAL (UTC ms), 0 if unknown.
func lastWrite(path string) int64 {
	var ms int64
	for _, p := range []string{path, path + "-wal"} {
		// An empty WAL only says that the file was opened.
		if fi, err := os.Stat(p); err == nil && fi.Size() > 0 && fi.ModTime().UnixMilli() > ms {
			ms = fi.ModTime().UnixMilli()
		}
	}
	return ms
}
