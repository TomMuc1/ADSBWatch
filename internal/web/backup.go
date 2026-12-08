package web

// Backup of all databases and the settings as one ZIP (SPEC 8).

import (
	"log"
	"net/http"
	"path/filepath"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
)

// backup serves GET /api/backup: consistent copies of the overflight database, the aircraft
// database, (only if one is loaded) the aircraft list and the settings in one ZIP. All copies are made
// before the first byte is sent, so a failure never leaves half a file at the browser.
// The temporary copies (*.dl.tmp in the data folder) are removed in every case.
// A GET takes the backup job slot (backupjob.go) until the ZIP is written; ?token= names it.
func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	loc, now := s.location(), s.now()
	token := r.URL.Query().Get("token")
	if token != "" && !validToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	if s.DBCopy == nil || s.ACCopy == nil || s.ACDir == nil {
		err := i18n.E("err.web.not_available")
		s.jobs.failed(token, now, err)
		http.Error(w, s.msg(r, err), http.StatusNotFound)
		return
	}
	setHeaders := func() {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="adsbwatch-backup-`+now.In(loc).Format("2006-01-02-1504")+`.zip"`)
		w.Header().Set("Cache-Control", "no-store")
	}
	if r.Method == http.MethodHead {
		setHeaders() // no copies just for the headers
		return
	}

	if err := s.jobs.start(jobDownload, token, now); err != nil {
		http.Error(w, s.msg(r, err), http.StatusConflict)
		return
	}
	// The outcome unless the handler gets to its end or to a known failure.
	var jobErr error = i18n.E("err.backup.aborted")
	defer func() { s.jobs.finish(s.now(), jobErr) }()

	src := backup.Source{Dir: s.ACDir(), Overflights: s.DBCopy, Metrics: s.MetricsCopy, Aircraft: s.ACCopy, List: s.RefCopy}
	if s.Config != nil {
		src.Settings = s.Config.Export
	}
	bundle, err := backup.Prepare(src)
	if err != nil {
		jobErr = i18n.E("err.download.copy", "error", err)
		http.Error(w, s.msg(r, jobErr), http.StatusConflict)
		return
	}
	defer bundle.Close() // runs before the slot is freed: the copies are gone by then

	setHeaders()
	if err := bundle.Write(w, now); err != nil {
		jobErr = i18n.E("err.backup.aborted")
		panic(http.ErrAbortHandler) // headers are out: cut the connection, no half file
	}
	jobErr = nil
	if s.BackupState != nil {
		if err := s.BackupState.Update(func(st *backup.State) { st.LastDownload = now.UnixMilli() }); err != nil {
			log.Printf("backup: %v", err)
		}
	}
}

type reminderDTO struct {
	Due bool `json:"due"`
	// Days since the last download, null = never downloaded.
	Days         *int          `json:"days"`
	LastDownload *int64        `json:"last_download"`
	Auto         autoBackupDTO `json:"auto"`
}

type autoBackupDTO struct {
	Enabled bool   `json:"enabled"`
	Dir     string `json:"dir,omitempty"`
	Newest  int64  `json:"newest_ms,omitempty"`
	Count   int    `json:"count"`
	Bytes   int64  `json:"bytes"`
	Error   string `json:"error,omitempty"`
}

// backupReminder serves GET /api/backup/reminder: whether a download is overdue, and the
// state of the automatic backup for the settings page.
func (s *Server) backupReminder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.BackupState == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	now := s.now()
	if err := s.BackupState.Started(now); err != nil {
		log.Printf("backup: %v", err)
	}
	st := s.BackupState.Load()
	out := reminderDTO{Due: st.Due(now)}
	if st.LastDownload > 0 {
		days := int(now.Sub(time.UnixMilli(st.LastDownload)) / (24 * time.Hour))
		if days < 0 {
			days = 0
		}
		out.Days, out.LastDownload = &days, &st.LastDownload
	}
	if s.BackupDir != "" {
		a := autoBackupDTO{Enabled: true, Dir: s.BackupDir}
		if filepath.Base(a.Dir) == ".adsbwatch-backups" { // in the home folder
			a.Dir = "~/" + filepath.Base(a.Dir)
		}
		if st.AutoError != "" {
			a.Error = i18n.Unpack(s.lang(r), st.AutoError)
		}
		sum, err := backup.Summary(s.BackupDir)
		if err != nil {
			a.Error = err.Error()
		} else if sum.Count > 0 {
			a.Newest, a.Count, a.Bytes = sum.Newest.UnixMilli(), sum.Count, sum.Bytes
		}
		out.Auto = a
	}
	writeJSON(w, out)
}

// backupDismiss serves POST /api/backup/reminder/dismiss {}: remind again in 30 days.
func (s *Server) backupDismiss(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.BackupState == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	now := s.now()
	if err := s.BackupState.Update(func(st *backup.State) { st.Dismissed = now.UnixMilli() }); err != nil {
		s.httpError(w, r, http.StatusInternalServerError, "err.web.save_failed", "error", err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}
