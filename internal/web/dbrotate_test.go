package web

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDBRotateAndArchives(t *testing.T) {
	s := cfgServer(t)
	if w := postBody(s, "/api/db/rotate", `{}`); w.Code != 404 {
		t.Errorf("without rotate func: %d", w.Code)
	}
	s.DBRotate = func() (string, error) { return "adsbwatch-20261124-1015.zip", nil }
	m := decode(t, postBody(s, "/api/db/rotate", `{}`))
	if m["ok"] != true || m["archive"] != "adsbwatch-20261124-1015.zip" {
		t.Errorf("rotate: %v", m)
	}
	s.DBRotate = func() (string, error) { return "", errors.New("Zu wenig freier Platz") }
	if w := postBody(s, "/api/db/rotate", `{}`); w.Code != 409 || decode(t, w)["error"] != "Zu wenig freier Platz" {
		t.Errorf("error case: %d %s", w.Code, w.Body)
	}
	if w := get(s.Handler(), "/api/db/rotate", "127.0.0.1:1"); w.Code != 405 {
		t.Errorf("GET rotate: %d", w.Code)
	}

	dir := filepath.Dir(s.Config.DBPath())
	os.WriteFile(filepath.Join(dir, "adsbwatch-20261101-0800.zip"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, "other.zip"), []byte("x"), 0o600)
	w := get(s.Handler(), "/api/db/archives", "127.0.0.1:1")
	m = decode(t, w)
	a := m["archives"].([]interface{})
	if len(a) != 1 || a[0].(map[string]interface{})["name"] != "adsbwatch-20261101-0800.zip" || m["can_rotate"] != true {
		t.Errorf("archives: %v", m)
	}
}
