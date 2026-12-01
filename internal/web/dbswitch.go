package web

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// postJSON checks method and content type (CSRF protection) and decodes the body into v.
func (s *Server) postJSON(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return false
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(v); err != nil {
		s.httpError(w, r, http.StatusBadRequest, "err.web.bad_input")
		return false
	}
	return true
}

// targetPath resolves the requested database path; empty means the default location.
func (s *Server) targetPath(p string) string {
	if p = strings.TrimSpace(p); p == "" {
		return s.Config.DefaultDBPath()
	}
	return p
}

// dbInspect serves POST /api/db/inspect {"path"}: what would a switch to that path mean?
// Nothing is created or changed.
func (s *Server) dbInspect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	p := s.targetPath(req.Path)
	out := map[string]interface{}{"path": p, "current_path": s.Config.DBPath(), "same": p == s.Config.DBPath()}
	if err := store.CheckWritable(p); err != nil {
		out["error"] = s.msg(r, err)
		writeJSON(w, out)
		return
	}
	fi := store.Inspect(p)
	fi.Error = s.tr(r, fi.Error)
	out["file"] = fi
	cur := false
	if s.DB != nil {
		if _, err := s.DB(); err == nil {
			cur = true
		}
	}
	out["current_ok"] = cur // the running database can be copied
	writeJSON(w, out)
}

// dbSwitch serves POST /api/db/switch {"path","mode"}: mode "copy" (take the data along),
// "new" (start empty) or "use" (use the existing file). On success the setting is changed and the
// service writes to the new file from the next flush on; the old file stays untouched.
func (s *Server) dbSwitch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	fail := func(code int, msg string) {
		writeJSONStatus(w, code, map[string]interface{}{"ok": false, "error": msg})
	}
	p := s.targetPath(req.Path)
	if p == s.Config.DBPath() {
		fail(http.StatusBadRequest, s.msg(r, i18n.E("err.db.same_path")))
		return
	}
	if err := store.CheckWritable(p); err != nil {
		fail(http.StatusUnprocessableEntity, s.msg(r, err))
		return
	}
	fi := store.Inspect(p)
	switch req.Mode {
	case "use":
		if !fi.Exists {
			fail(http.StatusConflict, s.msg(r, i18n.E("err.db.none_there")))
			return
		}
		if !fi.Valid {
			fail(http.StatusUnprocessableEntity, s.tr(r, fi.Error))
			return
		}
	case "copy", "new":
		if fi.Exists {
			fail(http.StatusConflict, s.msg(r, i18n.E("err.db.file_exists")))
			return
		}
		if req.Mode == "copy" {
			if s.DBCopy == nil {
				fail(http.StatusNotFound, s.msg(r, i18n.E("err.web.not_available")))
				return
			}
			if err := s.DBCopy(p); err != nil {
				fail(http.StatusConflict, s.msg(r, err))
				return
			}
		}
	default:
		fail(http.StatusBadRequest, "unknown mode (copy, new or use)")
		return
	}
	cfg := s.Config.Get()
	if strings.TrimSpace(req.Path) == "" {
		cfg.Database.Path = ""
	} else {
		cfg.Database.Path = p
	}
	if err := s.Config.Update(cfg); err != nil {
		var ve *config.ValidationError
		if errors.As(err, &ve) {
			fail(http.StatusUnprocessableEntity, strings.Join(ve.Messages(s.lang(r)), " "))
			return
		}
		fail(http.StatusUnprocessableEntity, s.msg(r, err))
		return
	}
	s.statsCache.clear()
	writeJSON(w, map[string]interface{}{"ok": true, "path": p, "mode": req.Mode})
}

func writeJSONStatus(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// volume is one suggested database location.
type volume struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Writable bool   `json:"writable"`
}

// dbVolumes serves GET /api/db/volumes: mounted drives under the platform drive folder as path suggestions.
func (s *Server) dbVolumes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	root := s.VolumesDir
	if root == "" {
		root = defaultVolumesDir
	}
	out := []volume{}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(root, e.Name())
		if st, err := os.Stat(p); err != nil || !st.IsDir() { // follows the "Macintosh HD" link
			continue
		}
		out = append(out, volume{e.Name(), p, store.CheckWritable(filepath.Join(p, "adsbwatch.db")) == nil})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	first := []volume{}
	for _, v := range extraVolumes(s.Config.DBPath()) {
		v.Writable = store.CheckWritable(filepath.Join(v.Path, "adsbwatch.db")) == nil
		first = append(first, v)
	}
	out = append(first, out...)
	writeJSON(w, struct {
		Root    string   `json:"root"`
		Volumes []volume `json:"volumes"`
	}{root, out})
}
