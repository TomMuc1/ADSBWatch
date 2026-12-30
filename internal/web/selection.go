package web

import (
	"encoding/json"
	"mime"
	"net/http"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/selection"
)

// selectionCount serves POST /api/selection/count: how many of the aircraft received right now a
// selection fits, wherever they are. The settings page asks it for what is typed, saved or not.
func (s *Server) selectionCount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	var sel selection.Selection
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&sel); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	c := config.Default()
	c.Zone.Selection = sel
	if p := c.Validate(); len(p) > 0 {
		s.refuse(w, r, http.StatusUnprocessableEntity, p[0])
		return
	}
	all, n := s.Tracker.Live(), 0
	for i := range all {
		var in acdb.Info
		if s.Lookup != nil {
			in = s.Lookup(all[i].Hex)
		}
		if sel.Selects(in.Aircraft(&all[i])) {
			n++
		}
	}
	writeJSON(w, map[string]int{"matches": n, "total": len(all)})
}
