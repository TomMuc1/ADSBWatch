package web

import (
	"net/http"
	"path/filepath"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/i18n"
)

// acdbInfo serves GET /api/acdb: size and state of the aircraft database.
func (s *Server) acdbInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.ACStats == nil {
		s.httpError(w, r, http.StatusNotFound, "err.acdb.not_available")
		return
	}
	st := s.ACStats()
	st.Error = s.tr(r, st.Error)
	backups := []acdb.BackupFile{}
	if s.ACDir != nil {
		backups = acdb.ListBackups(s.ACDir())
	}
	writeJSON(w, struct {
		acdb.Stats
		Backups []acdb.BackupFile `json:"backups"`
	}{st, backups})
}

// acdbBackup serves POST /api/acdb/backup: a ZIP copy next to aircraft.db.
func (s *Server) acdbBackup(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.ACBackup == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": s.msg(r, i18n.E("err.acdb.not_available"))})
		return
	}
	p, size, err := s.ACBackup()
	if err != nil {
		writeJSONStatus(w, http.StatusConflict, map[string]interface{}{"ok": false, "error": s.msg(r, err)})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "path": p, "file": filepath.Base(p), "size": size})
}
