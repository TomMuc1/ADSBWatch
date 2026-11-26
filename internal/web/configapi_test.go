package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

func cfgServer(t *testing.T) *Server {
	s := newServer()
	st, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Config = st
	return s
}

func put(s *Server, body, ctype string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("PUT", "/api/config", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1"
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestConfigGet(t *testing.T) {
	s := cfgServer(t)
	w := get(s.Handler(), "/api/config", "127.0.0.1:1")
	var got map[string]interface{}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got["house_set"] != false || got["zone"].(map[string]interface{})["height_to_m"].(float64) != 2000 {
		t.Errorf("%v", got)
	}
}

func TestConfigPutPartialAndNotify(t *testing.T) {
	s := cfgServer(t)
	called := false
	s.Config.Subscribe(func(o, n config.Config) { called = n.Zone.HeightToM == 1200 })
	w := put(s, `{"zone":{"height_to_m":1200},"house":{"lat":50.1,"lon":8.6}}`, "application/json; charset=utf-8")
	if w.Code != 200 || !called {
		t.Fatalf("%d %s called=%v", w.Code, w.Body, called)
	}
	c := s.Config.Get()
	if !c.HouseSet() || c.Zone.HeightToM != 1200 || c.Web.Port != 8090 {
		t.Errorf("%+v", c)
	}
	if strings.Contains(w.Body.String(), "restart_required") {
		t.Error("restart flag set without port change")
	}
}

func TestConfigPutRestartFlag(t *testing.T) {
	s := cfgServer(t)
	w := put(s, `{"web":{"port":9000}}`, "application/json")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"restart_required":true`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestConfigPutErrors(t *testing.T) {
	s := cfgServer(t)
	if w := put(s, `{"web":{"port":80}}`, "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), "Web port") {
		t.Errorf("invalid: %d %s", w.Code, w.Body)
	}
	if w := put(s, `{"bogus":1}`, "application/json"); w.Code != 400 {
		t.Errorf("unknown field: %d", w.Code)
	}
	if w := put(s, `{"zone":{"height_to_m":1500}}`, "text/plain"); w.Code != 415 {
		t.Errorf("content type: %d", w.Code)
	}
	if w := put(s, `{"zone":{"height_to_m":1500}}`, ""); w.Code != 415 {
		t.Errorf("no content type: %d", w.Code)
	}
	if s.Config.Get().Zone.HeightToM != 2000 {
		t.Error("config changed on error")
	}
}

func TestConfigUnavailableWithoutStore(t *testing.T) {
	if w := get(newServer().Handler(), "/api/config", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("%d", w.Code)
	}
}

func TestAircraftRelativeToHouse(t *testing.T) {
	s := cfgServer(t)
	// Without house: relative fields are null.
	var out []AircraftDTO
	json.Unmarshal(get(s.Handler(), "/api/aircraft", "127.0.0.1:1").Body.Bytes(), &out)
	for _, a := range out {
		if a.DistKm != nil {
			t.Fatalf("relative data without house: %+v", a)
		}
	}
	// House 1 degree south of DLH1 (50,8).
	if w := put(s, `{"house":{"lat":49,"lon":8}}`, "application/json"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	json.Unmarshal(get(s.Handler(), "/api/aircraft", "127.0.0.1:1").Body.Bytes(), &out)
	by := map[string]AircraftDTO{}
	for _, a := range out {
		by[a.Hex] = a
	}
	a := by["3c6444"] // 35000 ft baro, no GPS altitude
	if a.AltM == nil || *a.AltM < 10667.99 || *a.AltM > 10668.01 {
		t.Errorf("alt %v", a.AltM)
	}
	if a.DistKm == nil || *a.DistKm < 111.19 || *a.DistKm > 111.20 || *a.Bearing > 0.001 {
		t.Errorf("dist/bearing %v %v", a.DistKm, a.Bearing)
	}
	if a.SlantKm == nil || *a.SlantKm < *a.DistKm {
		t.Errorf("slant %v", a.SlantKm)
	}
	g := by["aaaaaa"] // on the ground, no position
	if g.AltM == nil || *g.AltM != 0 || g.DistKm != nil {
		t.Errorf("ground: %+v", g)
	}
	if by["bbbbbb"].AltM != nil {
		t.Error("aircraft without altitude must have null height")
	}
}

func TestSettingsPageEmbedded(t *testing.T) {
	w := get(newServer().Handler(), "/settings.html", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `data-i18n="title.settings"`) {
		t.Errorf("%d", w.Code)
	}
}

func postDBCheck(s *Server, body, ctype string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/db/check", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1"
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestDBCheck(t *testing.T) {
	s := cfgServer(t)
	var got struct {
		OK    bool   `json:"ok"`
		Path  string `json:"path"`
		Error string `json:"error"`
	}
	// empty path = default location, which is writable
	w := postDBCheck(s, `{"path":""}`, "application/json")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.OK || !strings.HasSuffix(got.Path, "adsbwatch.db") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// folder that does not exist (drive not mounted)
	w = postDBCheck(s, `{"path":"/Volumes/GibtEsNicht/x.db"}`, "application/json")
	got.OK = true
	json.Unmarshal(w.Body.Bytes(), &got)
	if got.OK || !strings.Contains(got.Error, "does not exist") {
		t.Fatalf("%s", w.Body)
	}
	if w := postDBCheck(s, `{"path":""}`, "text/plain"); w.Code != 415 {
		t.Fatalf("content type %d", w.Code)
	}
	if w := postDBCheck(s, `{`, "application/json"); w.Code != 400 {
		t.Fatalf("bad json %d", w.Code)
	}
}

// Errors shown in the UI follow the language: ?lang= of the request, then ?lang= of
// the page (Referer), then the configured language.
func TestErrorLanguage(t *testing.T) {
	s := cfgServer(t)
	try := func(target, referer string) string {
		r := httptest.NewRequest("PUT", target, strings.NewReader(`{"web":{"port":80}}`))
		r.RemoteAddr = "127.0.0.1:1"
		r.Header.Set("Content-Type", "application/json")
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	if b := try("/api/config", ""); !strings.Contains(b, "Web port: allowed") {
		t.Errorf("en: %s", b)
	}
	if b := try("/api/config?lang=es", ""); !strings.Contains(b, "Puerto web") {
		t.Errorf("?lang=es: %s", b)
	}
	if b := try("/api/config", "http://x/settings.html?lang=fr"); !strings.Contains(b, "Port web") {
		t.Errorf("referer fr: %s", b)
	}
	c := s.Config.Get()
	c.Language = "de"
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	if b := try("/api/config", ""); !strings.Contains(b, "Web-Port: erlaubt") {
		t.Errorf("config de: %s", b)
	}
	// stored texts (system events, database status) are translated when read
	s.Events = func(int) ([]store.Event, error) {
		return []store.Event{{TS: 1, Level: "info", Message: i18n.PackKey("event.db_opened", "path", "/x.db")}, {TS: 0, Level: "info", Message: "alter Text"}}, nil
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/system", nil)
	r.RemoteAddr = "127.0.0.1:1"
	s.Handler().ServeHTTP(w, r)
	if b := w.Body.String(); !strings.Contains(b, "Datenbank geöffnet: /x.db") || !strings.Contains(b, "alter Text") {
		t.Errorf("events: %s", b)
	}
}
