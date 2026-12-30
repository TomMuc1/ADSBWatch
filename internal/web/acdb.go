package web

import (
	"net/http"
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
	st.Error, st.FileError = s.tr(r, st.Error), s.tr(r, st.FileError)
	writeJSON(w, st)
}
