package web

import (
	"net/http"
	"net/url"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/units"
)

// i18nAPI serves GET /api/i18n[?lang=xx&units=yy]: all texts of one language, the
// unit system, the time zone and the display settings. Without a valid parameter the configured value is used.
func (s *Server) i18nAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	lang := s.lang(r)
	var c config.Config
	if s.Config != nil {
		c = s.Config.Get()
	}
	// tz is the zone in effect, tz_system that of this computer (for the settings page).
	writeJSON(w, map[string]interface{}{"tz": c.ZoneName(), "tz_system": config.SystemZone(), "lang": lang, "locale": i18n.Locale(lang), "texts": i18n.Table(lang), "units": s.units(r), "display": s.display()})
}

// display returns the configured display settings.
func (s *Server) display() config.Display {
	if s.Config != nil {
		return s.Config.Get().Display
	}
	return config.DefaultDisplay()
}

// units returns the unit system for a page: ?units= of the request, else the configured one.
func (s *Server) units(r *http.Request) string {
	if u := r.URL.Query().Get("units"); units.Valid(u) {
		return u
	}
	if s.Config != nil {
		if u := s.Config.Get().Units; units.Valid(u) {
			return u
		}
	}
	return units.Metric
}

// lang returns the language for texts in a response: ?lang= of the request, else
// ?lang= of the page that made it (Referer, the page preview), else the configured language.
func (s *Server) lang(r *http.Request) string {
	if l := r.URL.Query().Get("lang"); i18n.Valid(l) {
		return l
	}
	if ref, err := url.Parse(r.Referer()); err == nil {
		if l := ref.Query().Get("lang"); i18n.Valid(l) {
			return l
		}
	}
	if s.Config != nil {
		if l := s.Config.Get().Language; i18n.Valid(l) {
			return l
		}
	}
	return i18n.Default
}

// msg translates an error for the response to r.
func (s *Server) msg(r *http.Request, err error) string { return i18n.Msg(s.lang(r), err) }

// tr translates a stored text (see i18n.Pack) for the response to r.
func (s *Server) tr(r *http.Request, text string) string { return i18n.Unpack(s.lang(r), text) }

// httpError is http.Error with a translated text.
func (s *Server) httpError(w http.ResponseWriter, r *http.Request, code int, key string, args ...interface{}) {
	http.Error(w, s.msg(r, i18n.E(key, args...)), code)
}
