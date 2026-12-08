package web

import (
	"net/http"
	"os"
	"path/filepath"

	"adsbwatch/internal/store"
)

// dbInfo serves GET /api/db: file, size, last write, number of passes and first pass of the
// overflight database.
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
	out := map[string]interface{}{"path": path, "size_bytes": store.Disk(path).DBBytes, "ok": false}
	if ms := lastWrite(path); ms > 0 {
		out["written_ms"] = ms
	}
	out["metrics"] = s.metricsInfo(r, store.MetricsPath(path))
	if s.DB != nil {
		if db, err := s.DB(); err == nil {
			var n int
			var first *int64
			if db.SQL.QueryRow(`SELECT COUNT(*), MIN(first_ts) FROM passes`).Scan(&n, &first) == nil {
				out["ok"], out["passes"], out["first_ts"] = true, n, first
			}
		}
	}
	writeJSON(w, out)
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
