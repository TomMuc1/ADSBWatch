package web

import (
	"net/http"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/ownreceiver"
)

// Our own receiver dump1090-aw on this computer (SPEC 12).

type ownJobDTO struct {
	Action    string `json:"action"`
	Running   bool   `json:"running"`
	OK        bool   `json:"ok"`
	ElapsedMS int64  `json:"elapsed_ms"` // since its start
	Output    string `json:"output,omitempty"`
}

type ownReceiverDTO struct {
	Available bool `json:"available"` // there is a helper to switch it
	// Local: the address of the settings belongs to this computer.
	Local bool               `json:"local"`
	State *ownreceiver.State `json:"state,omitempty"`
	// Direct: our receiver is read, not the address of the settings.
	Direct bool       `json:"direct"`
	Error  string     `json:"error,omitempty"`
	Job    *ownJobDTO `json:"job,omitempty"`
	Gains  []string   `json:"gains,omitempty"`
	// NoAircraftData: only our receiver runs here, and no aircraft list is loaded.
	NoAircraftData bool `json:"no_aircraft_data"`
	// Push: our receiver is in use here, so that it can send to other computers.
	Push *pushDTO `json:"push,omitempty"`
}

type pushDTO struct {
	Possible bool   `json:"possible"` // the installed version can do it
	Needs    string `json:"needs"`
	// Targets are those of the settings, in their order.
	Targets []ownreceiver.Target `json:"targets"`
}

// ownReceiver serves GET /api/receiver and POST /api/receiver {"action", "gain"}.
func (s *Server) ownReceiver(w http.ResponseWriter, r *http.Request) {
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	if r.Method != http.MethodGet {
		s.ownReceiverJob(w, r)
		return
	}
	d := ownReceiverDTO{Direct: s.Direct != nil && s.Direct(), Local: ownreceiver.IsLocalURL(s.Config.Get().Receiver.URL),
		NoAircraftData: s.WithoutWeb != nil && s.WithoutWeb() && s.RefList != nil && !s.RefList.State().Loaded}
	if s.OwnReceiver == nil || !s.OwnReceiver.Available() {
		writeJSON(w, d)
		return
	}
	locked := s.locked(r)
	d.Available, d.Gains = true, ownreceiver.Gains
	if j, ok := s.OwnReceiver.Job(); ok {
		d.Job = &ownJobDTO{Action: j.Action, Running: j.Running, OK: j.OK(), ElapsedMS: s.now().Sub(time.UnixMilli(j.StartedMS)).Milliseconds()}
		if !locked {
			d.Job.Output = s.OwnReceiver.Output()
		}
	}
	if st, err := s.OwnReceiver.State(); err != nil {
		d.Error = s.msg(r, i18n.E("err.own.unreachable", "error", err.Error()))
	} else {
		if locked { // may name programs and settings of this computer
			st.Text, st.ExtraOptions = "", ""
		}
		if st.InUse == "dump1090-aw" {
			c := s.Config.Get()
			enabled := make([]bool, len(c.Push))
			for i, t := range c.Push {
				enabled[i] = t.Enabled
			}
			d.Push = &pushDTO{Possible: ownreceiver.CanPush(st.Installed), Needs: ownreceiver.PushVersion,
				Targets: s.OwnReceiver.TargetStates(enabled, c.PushLine(), st, s.now())}
		}
		st.Connectors = "" // addresses
		d.State = &st
	}
	writeJSON(w, d)
}

func (s *Server) ownReceiverJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
		Gain   string `json:"gain"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.OwnReceiver == nil || !s.OwnReceiver.Available() {
		s.refuse(w, r, http.StatusNotFound, i18n.E("err.own.not_available"))
		return
	}
	if req.Action == "enable" && !ownreceiver.IsLocalURL(s.Config.Get().Receiver.URL) {
		s.refuse(w, r, http.StatusConflict, i18n.E("err.own.other_device"))
		return
	}
	if err := s.OwnReceiver.Do(req.Action, req.Gain); err != nil {
		code := http.StatusConflict
		if err == ownreceiver.ErrBadInput {
			code = http.StatusBadRequest
		}
		s.refuse(w, r, code, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
