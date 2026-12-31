package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func send(s *Server, method, path, ctype, body string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1"
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func authPost(s *Server, path, body string, c *http.Cookie) *httptest.ResponseRecorder {
	return send(s, "POST", path, "application/json", body, c)
}

func cookieOf(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == unlockCookie {
			return c
		}
	}
	t.Fatalf("no cookie: %d %s", w.Code, w.Body)
	return nil
}

// guarded are all requests that need the password.
var guarded = [][2]string{
	{"PUT", "/api/config"}, {"POST", "/api/mail/test"}, {"POST", "/api/selection/count"}, {"POST", "/api/reflist/load"},
	{"POST", "/api/reflist/upload"}, {"POST", "/api/receiver"}, {"POST", "/api/marks"}, {"POST", "/api/reflist/remove"}, {"POST", "/api/backup/restore"},
	{"POST", "/api/backup/restore/apply"}, {"POST", "/api/backup/restore/cancel"},
	{"POST", "/api/db/clear"}, {"POST", "/api/metricsdb/clear"}, {"POST", "/api/acdb/clear"},
}

func TestSettingsLock(t *testing.T) {
	s := cfgServer(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	// Without a password everything works as before.
	if w := put(s, `{"zone":{"height_to_m":1500}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := get(s.Handler(), "/api/auth", "127.0.0.1:1"); !strings.Contains(w.Body.String(), `"required":false,"unlocked":true`) {
		t.Fatalf("%s", w.Body)
	}
	if w := authPost(s, "/api/auth/password", `{"password":"short"}`, nil); w.Code != 422 {
		t.Fatalf("short password: %d", w.Code)
	}
	if w := authPost(s, "/api/auth/password", `{}`, nil); w.Code != 400 {
		t.Fatalf("missing password: %d", w.Code)
	}
	w := authPost(s, "/api/auth/password", `{"password":"test-pass-1"}`, nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	own := cookieOf(t, w)
	if !own.HttpOnly || own.SameSite != http.SameSiteStrictMode || own.Path != "/" || own.MaxAge != 30*24*3600 {
		t.Errorf("cookie: %+v", own)
	}

	foreign := &http.Cookie{Name: unlockCookie, Value: token([]byte("another key"), now.Add(time.Hour))}
	for _, g := range guarded {
		for _, c := range []*http.Cookie{nil, foreign} {
			if w := send(s, g[0], g[1], "application/json", "{}", c); w.Code != 401 {
				t.Errorf("%s %s without cookie: %d", g[0], g[1], w.Code)
			}
		}
		if w := send(s, g[0], g[1], "application/json", "{}", own); w.Code == 401 {
			t.Errorf("%s %s with cookie: 401", g[0], g[1])
		}
	}
	if w := authPost(s, "/api/auth/password", `{"password":""}`, nil); w.Code != 401 || !s.Config.SettingsPasswordSet() {
		t.Errorf("password removed while locked: %d", w.Code)
	}

	// Reading stays open, but without mail settings and addresses.
	body := get(s.Handler(), "/api/config", "127.0.0.1:1").Body.String()
	for _, k := range []string{`"mail"`, `"mail_password_set"`, `"url"`} {
		if strings.Contains(body, k) {
			t.Errorf("locked config shows %s: %s", k, body)
		}
	}
	for _, k := range []string{`"zone"`, `"house"`, `"display"`, `"interval_sec"`} {
		if !strings.Contains(body, k) {
			t.Errorf("locked config lacks %s", k)
		}
	}
	full := send(s, "GET", "/api/config", "", "", own).Body.String()
	if !strings.Contains(full, `"mail"`) || !strings.Contains(full, `"url"`) || strings.Contains(full, "settings_") {
		t.Errorf("unlocked config: %s", full)
	}

	// Five wrong attempts pause all attempts.
	for i := 0; i < maxFails; i++ {
		if w := authPost(s, "/api/auth/unlock", `{"password":"wrong-pass"}`, nil); w.Code != 403 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if w := authPost(s, "/api/auth/unlock", `{"password":"test-pass-1"}`, nil); w.Code != 429 {
		t.Fatalf("no pause: %d", w.Code)
	}
	now = now.Add(failPause)
	second := cookieOf(t, authPost(s, "/api/auth/unlock", `{"password":"test-pass-1"}`, nil))
	if w := send(s, "PUT", "/api/config", "application/json", "{}", second); w.Code != 200 {
		t.Errorf("unlocked: %d", w.Code)
	}
	if c := cookieOf(t, authPost(s, "/api/auth/lock", `{}`, second)); c.MaxAge >= 0 || c.Value != "" {
		t.Errorf("lock keeps the cookie: %+v", c)
	}

	// Expired.
	now = now.Add(unlockFor)
	if w := send(s, "PUT", "/api/config", "application/json", "{}", second); w.Code != 401 {
		t.Errorf("expired cookie: %d", w.Code)
	}

	// Changing the password locks the other devices.
	third := cookieOf(t, authPost(s, "/api/auth/unlock", `{"password":"test-pass-1"}`, nil))
	changed := cookieOf(t, authPost(s, "/api/auth/password", `{"password":"test-pass-2"}`, third))
	if w := send(s, "PUT", "/api/config", "application/json", "{}", third); w.Code != 401 {
		t.Errorf("old cookie after change: %d", w.Code)
	}
	if w := authPost(s, "/api/auth/password", `{"password":""}`, changed); w.Code != 200 || s.Config.SettingsPasswordSet() {
		t.Errorf("remove: %d %s", w.Code, w.Body)
	}
	if w := put(s, `{}`, "application/json"); w.Code != 200 {
		t.Errorf("still locked: %d", w.Code)
	}
}
