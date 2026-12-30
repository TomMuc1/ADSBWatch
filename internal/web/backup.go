package web

// Backup of all databases and the settings as one ZIP (SPEC 8).

import (
	"log"
	"net/http"
	"strings"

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
		w.Header().Set("Content-Disposition", `attachment; filename="adsbwatch_backup_`+now.In(loc).Format("2006-01-02_1504")+`.zip"`)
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
	release := s.pending.hold()
	note := ""
	defer func() { release(s.now()); s.jobs.finishNote(s.now(), jobErr, note) }()

	src := backup.Source{Dir: s.ACDir(), Overflights: s.DBCopy, Metrics: s.MetricsCopy, Aircraft: s.ACCopy, List: s.RefCopy, Size: s.DBBytes, Free: s.Free}
	if s.Config != nil {
		src.Settings = s.Config.Export
	}
	bundle, err := backup.Prepare(r.Context(), src)
	if err == nil {
		defer bundle.Close() // runs before the slot is freed: the copies are gone by then
	}
	if r.Context().Err() != nil {
		panic(http.ErrAbortHandler) // the browser has gone, or the service ends: no empty file
	}
	if err != nil {
		jobErr = i18n.E("err.download.copy", "error", err)
		http.Error(w, s.msg(r, jobErr), http.StatusConflict)
		return
	}

	setHeaders()
	if err := bundle.Write(w, now); err != nil {
		jobErr = i18n.E("err.backup.aborted")
		panic(http.ErrAbortHandler) // headers are out: cut the connection, no half file
	}
	jobErr = nil
	if len(bundle.Missing) > 0 { // no backup to rely on
		note = i18n.PackKey("settings.dbs.downloaded_without", "names", strings.Join(bundle.Missing, ", "))
		return
	}
	if s.BackupState != nil {
		if err := s.BackupState.Update(func(st *backup.State) {
			if !st.Damage.Any() { // a copy of a damaged database is no backup
				st.LastDownload, st.Missing = now.UnixMilli(), backup.PerFile{}
			}
		}); err != nil {
			log.Printf("backup: %v", err)
		}
	}
}

// Values of reminderDTO.State.
const (
	reminderNone    = "none"    // nothing downloaded yet, but the first 30 days are not over
	reminderOK      = "ok"      // downloaded within the last 30 days
	reminderDue     = "due"     // longer ago, or never
	reminderDamaged = "damaged" // a database is damaged: do not ask for a copy of it (SPEC 8)
)

type reminderDTO struct {
	State string `json:"state"`
	// Days since the last download, null = never downloaded.
	Days         *int   `json:"days"`
	LastDownload *int64 `json:"last_download"`
}

// backupReminder serves GET /api/backup/reminder: the dot at "Settings" and its reason.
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
	out := reminderDTO{State: reminderNone}
	switch {
	case st.Damage.Any():
		out.State = reminderDamaged
	case st.Due(now):
		out.State = reminderDue
	case st.LastDownload > 0:
		out.State = reminderOK
	}
	if d, ok := st.Days(now); ok {
		out.Days, out.LastDownload = &d, &st.LastDownload
	}
	writeJSON(w, out)
}
