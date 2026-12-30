package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/config"
)

func TestConfigProblems(t *testing.T) {
	dir := t.TempDir()
	file := `{"links_version":2,"language":"de","web":{"port":80},"mail":{"recipients":["nope"]}}`
	if err := os.WriteFile(filepath.Join(dir, config.FileName), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer()
	s.Config = cs
	var fields []string
	ask := func() (count int, problems []string) {
		var r struct {
			Count    int      `json:"count"`
			Problems []string `json:"problems"`
			Fields   []string `json:"fields"`
		}
		w := send(s, "GET", "/api/config/problems", "", "", nil)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		fields = r.Fields
		return r.Count, r.Problems
	}
	if n, p := ask(); n != 2 || len(p) != 2 || !strings.Contains(strings.Join(p, " "), "Web-Port") {
		t.Errorf("open: %d %v", n, p)
	}
	if got := strings.Join(fields, " "); got != "mail.recipients web.port" && got != "web.port mail.recipients" {
		t.Errorf("fields: %s", got)
	}
	if err := cs.SetSettingsPassword("test-secret"); err != nil {
		t.Fatal(err)
	}
	if n, p := ask(); n != 2 || p == nil || len(p) != 0 || len(fields) != 0 {
		t.Errorf("locked: %d %v", n, p)
	}
	if err := cs.Update(cs.Get()); err != nil {
		t.Fatal(err)
	}
	if n, _ := ask(); n != 0 {
		t.Errorf("after saving: %d", n)
	}
}
