package web

import (
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
	"adsbwatch/internal/update"
)

const (
	keepUpdate  = 24 * time.Hour   // an ended update is shown this long
	updateSoon  = 30 * time.Second // after the click there must be a progress
	repairShell = "sudo adsbwatchd update --repair"
)

// updateClick is an update that was started here and has not told its progress yet.
type updateClick struct {
	mu      sync.Mutex
	at      time.Time
	version string
}

// New versions of ADSBWatch: the box "Version and update" of the settings page.

type updateDTO struct {
	Version string `json:"version"`
	Bits    int    `json:"bits"`
	// Possible: the running version is a published one, so that others can be compared with it.
	Possible bool           `json:"possible"`
	FoundMS  int64          `json:"found_ms,omitempty"` // last successful search
	Error    string         `json:"error,omitempty"`    // of the last search
	New      *newVersionDTO `json:"new,omitempty"`
	// Button: this computer has a helper that can start the update. Blocked is why that is not possible now.
	Button  bool          `json:"button"`
	Blocked string        `json:"blocked,omitempty"`
	Job     *updateJobDTO `json:"job,omitempty"`
	Repair  string        `json:"repair"` // command for the terminal if the new version does not answer
}

// updateJobDTO is the running or the last update.
type updateJobDTO struct {
	Version   string `json:"version"`
	Running   bool   `json:"running"`
	Step      string `json:"step"`
	Done      int64  `json:"done"`
	Total     int64  `json:"total"`
	ElapsedMS int64  `json:"elapsed_ms"`
	EndedMS   int64  `json:"ended_ms,omitempty"`
	Result    string `json:"result,omitempty"` // update.Result…
	Error     string `json:"error,omitempty"`
	Output    string `json:"output,omitempty"`
}

type newVersionDTO struct {
	Version  string   `json:"version"`
	Date     string   `json:"date"`
	Size     int64    `json:"size_bytes"`
	News     []string `json:"news"`
	Converts bool     `json:"converts"` // the databases, after which there is no way back
	Page     string   `json:"page"`
	Command  string   `json:"command"` // for the terminal
}

// updateJob returns the running update, or the last one while it still means something.
func (s *Server) updateJob(r *http.Request) *updateJobDTO {
	if s.UpdateDir == "" {
		return nil
	}
	now := s.now()
	p, ok := update.ReadProgress(s.UpdateDir)
	s.updateClick.mu.Lock()
	at, version := s.updateClick.at, s.updateClick.version
	s.updateClick.mu.Unlock()
	if !at.IsZero() && (!ok || p.StartedMS < at.UnixMilli() && !p.Running()) {
		p, ok = update.Progress{Version: version, From: s.Version, Step: update.StepLoading, StartedMS: at.UnixMilli()}, true
		if now.Sub(at) > updateSoon {
			p.EndedMS, p.Result, p.Error = at.UnixMilli(), update.ResultFailed, i18n.PackKey("err.update.not_started")
		}
	}
	if !ok {
		return nil
	}
	result := p.Outcome(s.Version)
	if !p.Running() && (now.Sub(time.UnixMilli(p.EndedMS)) > keepUpdate || result == update.ResultCancelled ||
		s.Version != p.Version && (s.Version != p.From || result == update.ResultDone)) { // another version was installed since
		return nil
	}
	d := &updateJobDTO{Version: p.Version, Running: p.Running(), Step: p.Step, Done: p.Done, Total: p.Total,
		ElapsedMS: now.UnixMilli() - p.StartedMS, EndedMS: p.EndedMS, Result: result}
	if !d.Running && result != update.ResultDone {
		d.Error = s.tr(r, p.Error)
		if !s.locked(r) { // may name folders and settings of this computer
			d.Output = p.Output
		}
	}
	return d
}

// updating reports whether an update is running.
func (s *Server) updating(r *http.Request) bool {
	j := s.updateJob(r)
	return j != nil && j.Running
}

// unlessUpdating keeps away what replaces files or restarts the service while an update does that.
func (s *Server) unlessUpdating(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && s.updating(r) {
			s.refuse(w, r, http.StatusConflict, i18n.E("err.update.running"))
			return
		}
		next(w, r)
	}
}

// updateBlocked returns why the update cannot be started now, nil if it can: too little space, or work that the end
// of the service would destroy or that takes long.
func (s *Server) updateBlocked(i update.Info) error {
	if s.CopiesOnCard() {
		return i18n.E("err.update.wait_backup")
	}
	if s.RefList != nil && s.RefList.State().Job.Running {
		return i18n.E("err.update.wait_list")
	}
	if s.Work != nil {
		if converting, _ := s.Work(); converting {
			return i18n.E("err.update.wait_convert")
		}
	}
	shrinking := store.Compacting()
	if s.Jobs != nil {
		for _, j := range s.Jobs() {
			shrinking = shrinking || j.Kind == store.JobDeleting
		}
	}
	if shrinking {
		return i18n.E("err.update.wait_shrink")
	}
	if j, ok := s.OwnReceiver.Job(); ok && j.Running {
		return i18n.E("err.own.busy")
	}
	if s.UpdateFree != nil {
		free, err := s.UpdateFree()
		if err != nil {
			return err
		}
		return i.CheckSpace(free)
	}
	return nil
}

// updateAPI serves GET /api/update and POST /api/update {"action": "look" | "install" | "cancel", "version"}.
func (s *Server) updateAPI(w http.ResponseWriter, r *http.Request) {
	if s.Update == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	possible := update.Valid(s.Version)
	button := possible && s.UpdateDir != "" && s.OwnReceiver != nil && s.OwnReceiver.Available()
	if r.Method != http.MethodGet {
		var req struct {
			Action  string `json:"action"`
			Version string `json:"version"`
		}
		if !s.postJSON(w, r, &req) {
			return
		}
		switch {
		case req.Action == "look" && possible:
			s.Update.Look(r.Context(), s.now()) // the answer tells its error
		case req.Action == "install" && button:
			if err := s.startUpdate(r, req.Version); err != nil {
				s.refuse(w, r, http.StatusConflict, err)
				return
			}
		case req.Action == "cancel" && button:
			if err := s.OwnReceiver.CancelUpdate(); err != nil {
				s.refuse(w, r, http.StatusConflict, err)
				return
			}
		default:
			s.httpError(w, r, http.StatusBadRequest, "err.web.bad_input")
			return
		}
	}
	found, err := s.Update.State()
	d := updateDTO{Version: s.Version, Bits: strconv.IntSize, Possible: possible, FoundMS: found, Button: button, Repair: repairShell, Job: s.updateJob(r)}
	if err != nil {
		d.Error = i18n.Msg(s.lang(r), err)
	}
	if i, ok := s.Update.Newer(); ok {
		d.New = &newVersionDTO{i.Version, i.Date, i.Size, i.NewsIn(s.lang(r)), i.Converts(s.Update.Schemas), update.PageURL(i.Version), i.Command()}
		if button && (d.Job == nil || !d.Job.Running) {
			if err := s.updateBlocked(i); err != nil {
				d.Blocked = s.msg(r, err)
			}
		}
	}
	writeJSON(w, d)
}

// startUpdate starts the update to a version, the one that the page has shown. If one is running already, it is
// that one the page will show.
func (s *Server) startUpdate(r *http.Request, version string) error {
	s.updateStart.Lock() // of two clicks the second one finds the first
	defer s.updateStart.Unlock()
	if s.updating(r) {
		return nil
	}
	i, ok := s.Update.Newer()
	if !ok || i.Version != version {
		return i18n.E("err.update.gone")
	}
	if err := s.updateBlocked(i); err != nil {
		return err
	}
	at := s.now() // before the progress of this update begins
	if err := s.OwnReceiver.StartUpdate(version); err != nil {
		return err
	}
	log.Printf("update: to %s started", version)
	s.updateClick.mu.Lock()
	s.updateClick.at, s.updateClick.version = at, version
	s.updateClick.mu.Unlock()
	return nil
}
