package web

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/alarm"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/store"

	"adsbwatch/internal/i18n"
)

func post(s *Server, path, ctype string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
	r.RemoteAddr = "127.0.0.1:1"
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestPasswordStoredSeparatelyAndNeverReturned(t *testing.T) {
	s := cfgServer(t)
	w := put(s, `{"mail":{"preset":"web.de","server":"smtp.web.de","port":587,"security":"starttls","user":"u@web.de","from":"","recipients":["a@b.de"],"max_per_hour":20},"mail_password":"top-secret"}`, "application/json")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "top-secret") || !strings.Contains(w.Body.String(), `"mail_password_set":true`) {
		t.Errorf("response: %s", w.Body)
	}
	if s.Config.MailPassword() != "top-secret" {
		t.Error("password not stored")
	}
	g := get(s.Handler(), "/api/config", "127.0.0.1:1")
	if strings.Contains(g.Body.String(), "top-secret") {
		t.Error("GET leaks password")
	}
	// A later PUT without the field keeps the password.
	if w := put(s, `{"zone":{"height_to_m":1500}}`, "application/json"); w.Code != 200 || s.Config.MailPassword() != "top-secret" {
		t.Errorf("password lost: %d", w.Code)
	}
}

func TestPasswordRejectedAndConfigUntouched(t *testing.T) {
	s := cfgServer(t)
	w := put(s, `{"zone":{"height_to_m":1500},"mail_password":"a\nb"}`, "application/json")
	if w.Code != 422 || s.Config.Get().Zone.HeightToM == 1500 || s.Config.MailPasswordSet() {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestMailTest(t *testing.T) {
	s := cfgServer(t)
	var gotSet mailer.Settings
	var gotTo []string
	var sendErr error
	calls := 0
	s.MailSender = func(m mailer.Settings, to []string, _ mailer.Message) error {
		calls++
		gotSet, gotTo = m, to
		return sendErr
	}
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	if w := post(s, "/api/mail/test", ""); w.Code != 415 {
		t.Errorf("content type not enforced: %d", w.Code)
	}
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), "mail address") {
		t.Errorf("no recipient: %d %s", w.Code, w.Body)
	}
	put(s, `{"mail":{"preset":"web.de","server":"smtp.web.de","port":587,"security":"starttls","user":"u@web.de","from":"","recipients":["a@b.de"],"max_per_hour":20},"mail_password":"pw1"}`, "application/json")
	w := post(s, "/api/mail/test", "application/json")
	if w.Code != 200 || calls != 1 {
		t.Fatalf("%d %s calls=%d", w.Code, w.Body, calls)
	}
	if gotSet.Server != "smtp.web.de" || gotSet.Password != "pw1" || gotSet.From != "u@web.de" || len(gotTo) != 1 {
		t.Errorf("settings: %+v %v", gotSet, gotTo)
	}
	if strings.Contains(w.Body.String(), "pw1") {
		t.Error("password in response")
	}
	// Rate limit: a second test within 10 s is refused without sending.
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 429 || calls != 1 {
		t.Errorf("rate limit: %d calls=%d", w.Code, calls)
	}
	// Errors from the sender are shown to the user.
	now = now.Add(time.Minute)
	sendErr = i18n.E("err.smtp.auth", "error", "535 bad", "hint", i18n.E(mailer.AuthHint))
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 502 || !strings.Contains(w.Body.String(), "external access") {
		t.Errorf("sender error: %d %s", w.Code, w.Body)
	}
}

func TestMailTestNeedsSender(t *testing.T) {
	s := cfgServer(t)
	s.MailSender = func(mailer.Settings, []string, mailer.Message) error { return nil }
	put(s, `{"mail":{"preset":"web.de","server":"smtp.web.de","port":587,"security":"starttls","user":"name","from":"","recipients":["a@b.de"],"max_per_hour":20}}`, "application/json")
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), "sender") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestAlarmsAPI(t *testing.T) {
	s := cfgServer(t)
	if w := get(s.Handler(), "/api/alarms", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("without protocol: %d", w.Code)
	}
	p, _ := alarm.OpenProtocol("", 10)
	p.Add(alarm.Entry{Rule: "Alt", Status: "gesendet"})
	p.Add(alarm.Entry{Rule: "Neu", Status: "Fehler", Error: "boom", Attempt: 1})
	s.Alarms = p
	w := get(s.Handler(), "/api/alarms", "127.0.0.1:1")
	var rep struct {
		Total  int
		Alarms []map[string]interface{}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rep) != nil || len(rep.Alarms) != 2 || rep.Total != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := rep.Alarms
	if got[0]["rule"] != "Neu" || got[0]["error"] != "boom" || got[1]["rule"] != "Alt" {
		t.Errorf("order/content: %v", got)
	}
}

func TestAlarmsAPIFromDatabaseWithFallback(t *testing.T) {
	s := cfgServer(t)
	id := int64(7)
	s.AlarmList = func(store.AlarmPaging) ([]alarm.Entry, int, error) {
		return []alarm.Entry{{Rule: "DB", PassID: &id, Status: "gesendet"}}, 201, nil
	}
	w := get(s.Handler(), "/api/alarms", "127.0.0.1:1")
	var rep struct {
		Total  int
		Alarms []map[string]interface{}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rep) != nil || len(rep.Alarms) != 1 || rep.Total != 201 || rep.Alarms[0]["rule"] != "DB" || rep.Alarms[0]["pass_id"] != float64(7) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Database down: without memory log -> 503, with it -> memory entries.
	s.AlarmList = func(store.AlarmPaging) ([]alarm.Entry, int, error) { return nil, 0, errors.New("weg") }
	if w := get(s.Handler(), "/api/alarms", "127.0.0.1:1"); w.Code != 503 {
		t.Errorf("no fallback: %d", w.Code)
	}
	p, _ := alarm.OpenProtocol("", 10)
	p.Add(alarm.Entry{Rule: "Mem", Status: "gesendet"})
	s.Alarms = p
	w = get(s.Handler(), "/api/alarms", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Mem"`) || !strings.Contains(w.Body.String(), `"error":"Alert log not reachable"`) {
		t.Errorf("fallback: %d %s", w.Code, w.Body)
	}
	if w := get(s.Handler(), "/api/alarms?page=2", "127.0.0.1:1"); w.Code != 200 || strings.Contains(w.Body.String(), `"Mem"`) {
		t.Errorf("fallback, page 2: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"sort=nope", "page=0", "page=x"} {
		if w := get(s.Handler(), "/api/alarms?"+q, "127.0.0.1:1"); w.Code != 400 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	// Empty database list is [] not null.
	s.AlarmList = func(store.AlarmPaging) ([]alarm.Entry, int, error) { return nil, 0, nil }
	if w := get(s.Handler(), "/api/alarms", "127.0.0.1:1"); !strings.Contains(w.Body.String(), `"alarms":[]`) {
		t.Errorf("empty: %s", w.Body)
	}
}

// The test mail names the time in the zone of the settings.
func TestMailTestZone(t *testing.T) {
	s := cfgServer(t)
	s.Now = func() time.Time { return time.Date(2026, 12, 29, 20, 15, 0, 0, time.UTC) }
	c := s.Config.Get()
	c.Timezone, c.Mail.Server, c.Mail.User, c.Mail.From, c.Mail.Recipients = "Asia/Kolkata", "mail.example.com", "a@example.com", "a@example.com", []string{"b@example.com"}
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	text := ""
	s.MailSender = func(_ mailer.Settings, _ []string, m mailer.Message) error { text = m.Text; return nil }
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 200 || !strings.Contains(text, "30/12/2026 01:45:00") {
		t.Errorf("%d %s: %s", w.Code, w.Body, text)
	}
}
