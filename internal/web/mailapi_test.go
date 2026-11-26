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
	s.MailSender = func(m mailer.Settings, to []string, subj, body string) error {
		calls++
		gotSet, gotTo = m, to
		return sendErr
	}
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	if w := post(s, "/api/mail/test", ""); w.Code != 415 {
		t.Errorf("content type not enforced: %d", w.Code)
	}
	if w := post(s, "/api/mail/test", "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), "recipient") {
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
	s.MailSender = func(mailer.Settings, []string, string, string) error { return nil }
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
	var got []map[string]interface{}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got[0]["rule"] != "Neu" || got[0]["error"] != "boom" || got[1]["rule"] != "Alt" {
		t.Errorf("order/content: %v", got)
	}
}

func TestAlarmsAPIFromDatabaseWithFallback(t *testing.T) {
	s := cfgServer(t)
	id := int64(7)
	s.AlarmList = func() ([]alarm.Entry, error) {
		return []alarm.Entry{{Rule: "DB", PassID: &id, Status: "gesendet"}}, nil
	}
	w := get(s.Handler(), "/api/alarms", "127.0.0.1:1")
	var got []map[string]interface{}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 1 || got[0]["rule"] != "DB" || got[0]["pass_id"] != float64(7) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Database down: without memory log -> 503, with it -> memory entries.
	s.AlarmList = func() ([]alarm.Entry, error) { return nil, errors.New("weg") }
	if w := get(s.Handler(), "/api/alarms", "127.0.0.1:1"); w.Code != 503 {
		t.Errorf("no fallback: %d", w.Code)
	}
	p, _ := alarm.OpenProtocol("", 10)
	p.Add(alarm.Entry{Rule: "Mem", Status: "gesendet"})
	s.Alarms = p
	w = get(s.Handler(), "/api/alarms", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Mem"`) {
		t.Errorf("fallback: %d %s", w.Code, w.Body)
	}
	// Empty database list is [] not null.
	s.AlarmList = func() ([]alarm.Entry, error) { return nil, nil }
	if w := get(s.Handler(), "/api/alarms", "127.0.0.1:1"); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("empty: %s", w.Body)
	}
}
