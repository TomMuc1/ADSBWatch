package web

// Endpoints of the aircraft list (SPEC 3a).

import (
	"errors"
	"mime"
	"net/http"
	"strings"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
)

type reflistJobDTO struct {
	Running bool   `json:"running"`
	Phase   string `json:"phase,omitempty"` // download, import, apply, held
	Done    int64  `json:"done_bytes"`
	Total   int64  `json:"total_bytes"`    // 0 = unknown
	Part    int    `json:"part,omitempty"` // address being loaded of parts
	Parts   int    `json:"parts,omitempty"`
	Error   string `json:"error,omitempty"`
}

type reflistDTO struct {
	Loaded  bool                 `json:"loaded"`
	Origins []reflist.SourceInfo `json:"origins,omitempty"`
	Entries int                  `json:"entries,omitempty"` // different aircraft in the list
	Job     reflistJobDTO        `json:"job"`
}

func (s *Server) reflistState(r *http.Request) reflistDTO {
	st := s.RefList.State()
	d := reflistDTO{Loaded: st.Loaded, Job: reflistJobDTO{Running: st.Job.Running, Phase: st.Job.Phase,
		Done: st.Job.Done, Total: st.Job.Total, Part: st.Job.Part, Parts: st.Job.Parts}}
	if st.Loaded {
		d.Origins, d.Entries = append([]reflist.SourceInfo(nil), st.Origin.Sources...), st.Origin.Entries
		if s.locked(r) { // like the addresses in the settings (lockedConfig)
			for i := range d.Origins {
				d.Origins[i].Source = ""
			}
		}
	}
	if st.Job.Err != nil {
		d.Job.Error = s.msg(r, st.Job.Err)
	}
	return d
}

// reflistInfo serves GET /api/reflist.
func (s *Server) reflistInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.RefList == nil {
		s.httpError(w, r, http.StatusNotFound, "err.reflist.not_available")
		return
	}
	writeJSON(w, s.reflistState(r))
}

// reflistReply answers a request that started a job, or says why it did not.
func (s *Server) reflistReply(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		code := http.StatusUnprocessableEntity
		if errors.Is(err, reflist.ErrBusy) {
			code = http.StatusConflict
		}
		writeJSONStatus(w, code, map[string]interface{}{"ok": false, "error": s.msg(r, err)})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

// reflistLoad serves POST /api/reflist/load {"urls"}: up to three addresses, in order of
// precedence. They are saved in the settings, then the list is loaded in the background.
func (s *Server) reflistLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URLs []string `json:"urls"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.RefList == nil {
		s.httpError(w, r, http.StatusNotFound, "err.reflist.not_available")
		return
	}
	urls := make([]string, 0, len(req.URLs))
	for _, u := range req.URLs {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		s.reflistReply(w, r, i18n.E("err.reflist.no_address"))
		return
	}
	if len(urls) > config.MaxReflistURLs {
		s.reflistReply(w, r, i18n.E("err.cfg.reflist_urls", "max", config.MaxReflistURLs))
		return
	}
	for _, u := range urls {
		if !config.WebAddress(u) {
			s.reflistReply(w, r, i18n.E("err.reflist.url"))
			return
		}
	}
	if s.RefList.State().Job.Running {
		s.reflistReply(w, r, reflist.ErrBusy)
		return
	}
	if err := s.Config.ChangeField("reflist.urls", func(c *config.Config) { c.Reflist.URLs = urls }); err != nil {
		s.httpError(w, r, http.StatusInternalServerError, "err.web.save_failed", "error", err)
		return
	}
	s.reflistReply(w, r, s.RefList.LoadURLs(urls))
}

// reflistUpload serves POST /api/reflist/upload?name=<file>; the body is the file.
func (s *Server) reflistUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	// Not a "simple" content type: the browser asks first (CORS preflight), so other web
	// pages cannot load a list.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/octet-stream" {
		http.Error(w, "Content-Type must be application/octet-stream", http.StatusUnsupportedMediaType)
		return
	}
	if s.RefList == nil {
		s.httpError(w, r, http.StatusNotFound, "err.reflist.not_available")
		return
	}
	s.reflistReply(w, r, s.RefList.Upload(r.URL.Query().Get("name"), r.Body, r.ContentLength))
}

// reflistRemove serves POST /api/reflist/remove {}.
func (s *Server) reflistRemove(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.RefList == nil {
		s.httpError(w, r, http.StatusNotFound, "err.reflist.not_available")
		return
	}
	s.reflistReply(w, r, s.RefList.Remove())
}
