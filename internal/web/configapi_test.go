package web

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestConfigPutDisplay(t *testing.T) {
	s := cfgServer(t)
	i18nDisplay := func() config.Display {
		w := get(s.Handler(), "/api/i18n", "127.0.0.1:1")
		var got struct {
			Display config.Display `json:"display"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return got.Display
	}
	if got := i18nDisplay(); got != config.DefaultDisplay() {
		t.Errorf("default: %+v", got)
	}
	if w := put(s, `{"display":{"labels":{"extra":"type"}}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want := config.DefaultDisplay()
	want.Labels.Extra = config.ExtraType
	if got := s.Config.Get().Display; got != want {
		t.Errorf("stored: %+v", got)
	}
	if got := i18nDisplay(); got != want {
		t.Errorf("i18n: %+v", got)
	}
	if w := put(s, `{"display":{"labels":{"name":"xyz"}}}`, "application/json"); w.Code != 422 {
		t.Errorf("invalid name: %d %s", w.Code, w.Body)
	}
	if w := put(s, `{"display":{"links":{"call":""}}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want.Links.Call = ""
	if got := s.Config.Get().Display; got != want {
		t.Errorf("empty link: %+v", got)
	}
	if w := put(s, `{"display":{"links":{"hex":"javascript:alert(1)"}}}`, "application/json"); w.Code != 422 {
		t.Errorf("script link: %d %s", w.Code, w.Body)
	}
	if got := s.Config.Get().Display; got != want {
		t.Errorf("changed by invalid link: %+v", got)
	}
}

// Two windows: what the other one has saved stays, and changed alert rules are not overwritten.
func TestConfigPutFromTwoWindows(t *testing.T) {
	s := cfgServer(t)
	rule := func(name string) string {
		return `{"name":"` + name + `","enabled":true,"radius_km":3,"height_from_m":0,"height_to_m":2000,"category":"","match":[],"emergency_only":false,"einsatz":"","lockout_min":30}`
	}
	if w := put(s, `{"alarm":{"rules":[`+rule("a")+`]},"before":{"alarm.rules":[]}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := put(s, `{"zone":{"radius_km":9}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w := put(s, `{"language":"de","alarm":{"rules":[`+rule("b")+`]},"before":{"alarm.rules":[]}}`, "application/json")
	if c := s.Config.Get(); w.Code != 409 || !strings.Contains(w.Body.String(), "another window") || c.Alarm.Rules[0].Name != "a" || c.Language != "en" {
		t.Errorf("%d %s %+v", w.Code, w.Body, c.Alarm)
	}
	w = put(s, `{"alarm":{"rules":[`+rule("b")+`]},"before":{"alarm.rules":[`+rule("a")+`]}}`, "application/json")
	if c := s.Config.Get(); w.Code != 200 || len(c.Alarm.Rules) != 1 || c.Alarm.Rules[0].Name != "b" || c.Zone.RadiusKm != 9 {
		t.Errorf("%d %s %+v", w.Code, w.Body, c)
	}
}

// The same for the other lists: targets, recipients, selection, names.
func TestConfigPutListsFromTwoWindows(t *testing.T) {
	s := cfgServer(t)
	target := func(host string) string {
		return `{"name":"x","enabled":true,"host":"` + host + `","port":30004,"reduced":false}`
	}
	for _, c := range []struct{ name, first, second, loaded string }{
		{"push", `"push":[` + target("a.example.com") + `]`, `"push":[` + target("b.example.com") + `]`, `[` + target("a.example.com") + `]`},
		{"mail.recipients", `"mail":{"recipients":["a@example.com"]}`, `"mail":{"recipients":["b@example.com"]}`, `["a@example.com"]`},
		{"zone.only", `"zone":{"only":["DLH*"]}`, `"zone":{"only":["AUA*"]}`, `["DLH*"]`},
		{"web.names", `"web":{"names":["a.example.com"]}`, `"web":{"names":["b.example.com"]}`, `["a.example.com"]`},
	} {
		send := func(change, before string, want int) {
			t.Helper()
			if w := put(s, `{`+change+`,"before":{"`+c.name+`":`+before+`}}`, "application/json"); w.Code != want {
				t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
			}
		}
		send(c.first, `[]`, 200)
		send(c.second, `[]`, 409) // loaded before the other window has saved
		send(c.second, c.loaded, 200)
	}
}

func TestConfigPutWrongType(t *testing.T) {
	w := put(cfgServer(t), `{"receiver":{"offline_minutes":99999999999999999999}}`, "application/json")
	if b := w.Body.String(); w.Code != 422 || strings.Contains(b, "json:") || !strings.Contains(b, "receiver.offline_minutes") {
		t.Errorf("%d %s", w.Code, b)
	}
}

// What another window saves while the size limit is being worked out is not lost, and the yes to the shown date
// counts for ten minutes, although the date moves.
func TestLimitMeanwhile(t *testing.T) {
	s := limitServer(t)
	now := s.now()
	s.Now = func() time.Time { return now }
	db := s.DB
	s.DB = func() (*store.DB, error) {
		if err := s.Config.Change(func(c *config.Config, _ *string) error { c.Zone.RadiusKm = 42; return nil }); err != nil {
			t.Error(err)
		}
		return db()
	}
	if w := put(s, `{"database":{"max_gb":2}}`, "application/json"); w.Code != 409 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s.limitAsked.before = "2020-01-01" // the date shown was an earlier one
	yes := `{"language":"fr","database":{"max_gb":2},"confirm_delete_before":"2020-01-01"}`
	now = now.Add(10 * time.Minute)
	if w := put(s, yes, "application/json"); w.Code != 409 {
		t.Errorf("after 10 minutes: %d %s", w.Code, w.Body)
	}
	s.limitAsked.before = "2020-01-01"
	now = now.Add(9 * time.Minute)
	if w := put(s, yes, "application/json"); w.Code != 200 {
		t.Errorf("after 9 minutes: %d %s", w.Code, w.Body)
	}
	if c := s.Config.Get(); c.Zone.RadiusKm != 42 || c.Database.MaxGB != 2 || c.Language != "fr" {
		t.Errorf("%+v", c)
	}
}

// A port that another program uses would leave the service without pages after its next start.
func TestConfigPutPortTaken(t *testing.T) {
	s := cfgServer(t)
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	body := fmt.Sprintf(`{"web":{"port":%d}}`, port)
	if w := put(s, body, "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), fmt.Sprint(port)) || !strings.Contains(w.Body.String(), `"fields":["web.port"]`) {
		t.Errorf("taken: %d %s", w.Code, w.Body)
	}
	// The one the service answers on is taken by itself.
	srv := &http.Server{Handler: s.Handler()}
	go srv.Serve(ln)
	defer srv.Close()
	r, _ := http.NewRequest("PUT", fmt.Sprintf("http://localhost:%d/api/config", port), strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != 200 {
		t.Errorf("own port: %v %v", resp, err)
	}
	// It is not asked again while it stays the same.
	if w := put(s, `{"web":{"port":`+fmt.Sprint(port)+`},"language":"de"}`, "application/json"); w.Code != 200 {
		t.Errorf("unchanged: %d %s", w.Code, w.Body)
	}
}

// The stored mail password does not go to a server that somebody else has entered.
func TestMailServerNeedsPassword(t *testing.T) {
	s := cfgServer(t)
	send := func(body string, code int, field string) {
		t.Helper()
		if w := put(s, body, "application/json"); w.Code != code || !strings.Contains(w.Body.String(), field) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	send(`{"mail":{"user":"u@example.org"},"mail_password":"test-secret"}`, 200, "")
	for _, change := range []string{`"server":"smtp.evil.example"`, `"port":26`, `"security":"tls"`, `"user":"x"`} {
		send(`{"mail":{"preset":"custom",`+change+`}}`, 422, `"mail_password"`)
	}
	if m := s.Config.Get().Mail; m.Server != "smtp.web.de" || s.Config.MailPassword() != "test-secret" {
		t.Errorf("changed: %+v", m)
	}
	send(`{"mail":{"recipients":["a@example.org"]}}`, 200, "") // the same account
	// Not in two steps either.
	send(`{"mail":{"preset":"custom","user":"","server":"smtp.evil.example"}}`, 200, "")
	send(`{"mail":{"user":"u@example.org"}}`, 422, `"mail_password"`)
	send(`{"mail":{"user":"u@example.org"},"mail_password":"other"}`, 200, "")
	if s.Config.MailPassword() != "other" {
		t.Error("new password not saved")
	}
	send(`{"mail":{"security":"none"},"mail_password":"other"}`, 422, `"mail.user"`)
	send(`{"mail":{"security":"none","server":"localhost"},"mail_password":"other"}`, 200, "")
	send(`{"alarm":{"rules":[{"name":"Summary","enabled":true,"radius_km":3,"height_to_m":100}]}}`, 422, `"rules.0.name"`)
}
