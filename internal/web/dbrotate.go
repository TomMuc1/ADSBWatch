package web

import (
	"net/http"
	"path/filepath"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// dbArchives serves GET /api/db/archives: the current database (size, passes, first pass) and
// the archives (adsbwatch-*.zip / .db) in the same folder.
func (s *Server) dbArchives(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	path := s.Config.DBPath()
	cur := map[string]interface{}{"path": path, "size_bytes": store.Disk(path).DBBytes, "ok": false}
	if s.DB != nil {
		if db, err := s.DB(); err == nil {
			var n int
			var first *int64
			if db.SQL.QueryRow(`SELECT COUNT(*), MIN(first_ts) FROM passes`).Scan(&n, &first) == nil {
				cur["ok"], cur["passes"], cur["first_ts"] = true, n, first
			}
		}
	}
	writeJSON(w, map[string]interface{}{"dir": filepath.Dir(path), "current": cur, "archives": store.ListArchives(filepath.Dir(path)), "can_rotate": s.DBRotate != nil})
}

// dbRotate serves POST /api/db/rotate: archive the current database and start a new one.
func (s *Server) dbRotate(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.DBRotate == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": s.msg(r, i18n.E("err.web.not_available"))})
		return
	}
	name, err := s.DBRotate()
	if err != nil {
		code := http.StatusConflict
		if err == store.ErrNoDB {
			code = http.StatusServiceUnavailable
		}
		writeJSONStatus(w, code, map[string]interface{}{"ok": false, "error": s.msg(r, err)})
		return
	}
	s.statsCache.clear() // the new database has the same path
	writeJSON(w, map[string]interface{}{"ok": true, "archive": name})
}
