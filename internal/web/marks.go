package web

import (
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

// maxMarkText is the length of the text of a mark in characters.
const maxMarkText = 60

// MarkStore keeps the marks in the reception curves (store.Writer).
type MarkStore interface {
	Marks(from, to time.Time) ([]store.Mark, error)
	SaveMark(id int64, at time.Time, text string) (found bool, err error)
	DeleteMark(id int64) error
}

type markDTO struct {
	ID   int64  `json:"id"`
	T    int64  `json:"t"`    // UTC ms
	Date string `json:"date"` // and Time: in the time zone of the settings, for the fields of the form
	Time string `json:"time"`
	Text string `json:"text"`
	Own  bool   `json:"own"` // made by the user: can be changed
}

// marksAPI serves GET /api/marks with the range of /api/metrics, and POST /api/marks: {"date", "time", "text"} makes a
// mark, with "id" it changes one, {"id", "delete": true} removes one.
func (s *Server) marksAPI(w http.ResponseWriter, r *http.Request) {
	if s.Marks == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	if r.Method != http.MethodGet {
		s.changeMark(w, r)
		return
	}
	now := s.now()
	m, err := parseMetricsQuery(r.URL.Query(), now, s.location(), time.Time{})
	if err != nil {
		http.Error(w, s.msg(r, err), http.StatusBadRequest)
		return
	}
	from, to := m.r.From, m.r.To
	if !m.window && m.span == 0 {
		from = time.Unix(0, 0) // everything
	}
	if to.Equal(now) {
		to = now.Add(time.Second) // with the one made just now
	}
	ms, err := s.Marks.Marks(from, to)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	out := []markDTO{}
	for _, m := range ms {
		at := time.Unix(m.TS, 0).In(s.location())
		d := markDTO{ID: m.ID, T: m.TS * 1000, Date: at.Format("2006-01-02"), Time: at.Format("15:04"), Text: m.Text, Own: m.Kind == store.MarkUser}
		if !d.Own {
			d.Text = i18n.Unpack(s.lang(r), m.Text)
		}
		out = append(out, d)
	}
	writeJSON(w, out)
}

func (s *Server) changeMark(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     int64  `json:"id"`
		Delete bool   `json:"delete"`
		Date   string `json:"date"`
		Time   string `json:"time"`
		Text   string `json:"text"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	if req.Delete {
		if err := s.Marks.DeleteMark(req.ID); err != nil {
			s.dbFail(w, r, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	at, err := time.ParseInLocation("2006-01-02 15:04", req.Date+" "+req.Time, s.location())
	if err != nil {
		s.refuse(w, r, http.StatusUnprocessableEntity, i18n.E("err.marks.time"))
		return
	}
	if at.Unix() < 0 { // no period reaches further back
		s.refuse(w, r, http.StatusUnprocessableEntity, i18n.E("err.marks.past"))
		return
	}
	if at.After(s.now()) {
		s.refuse(w, r, http.StatusUnprocessableEntity, i18n.E("err.marks.future"))
		return
	}
	text := strings.TrimSpace(req.Text)
	if n := utf8.RuneCountInString(text); n == 0 || n > maxMarkText || strings.IndexFunc(text, unicode.IsControl) >= 0 {
		s.refuse(w, r, http.StatusUnprocessableEntity, i18n.E("err.marks.text", "max", maxMarkText))
		return
	}
	found, err := s.Marks.SaveMark(req.ID, at, text)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	if !found {
		s.refuse(w, r, http.StatusNotFound, i18n.E("err.marks.gone"))
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
