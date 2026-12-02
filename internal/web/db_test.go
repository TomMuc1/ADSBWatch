package web

import (
	"path/filepath"
	"testing"

	"adsbwatch/internal/store"
)

func TestDBInfo(t *testing.T) {
	s := cfgServer(t)
	m := decode(t, get(s.Handler(), "/api/db", "127.0.0.1:1"))
	if m["ok"] != false || filepath.Base(m["path"].(string)) != "adsbwatch.db" {
		t.Errorf("without database: %v", m)
	}
	d, err := store.Open(s.Config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.SQL.Exec(`INSERT INTO passes(hex, first_ts) VALUES ('a', 5000), ('b', 3000)`); err != nil {
		t.Fatal(err)
	}
	s.DB = func() (*store.DB, error) { return d, nil }
	m = decode(t, get(s.Handler(), "/api/db", "127.0.0.1:1"))
	if m["ok"] != true || m["passes"] != float64(2) || m["first_ts"] != float64(3000) || m["size_bytes"] == float64(0) {
		t.Errorf("%v", m)
	}
	if w := postBody(s, "/api/db", `{}`); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
}

// The database path can only be changed in config.json: saving the settings keeps it.
func TestConfigKeepsDatabasePath(t *testing.T) {
	s := cfgServer(t)
	c := s.Config.Get()
	want := filepath.Join(t.TempDir(), "mine.db")
	c.Database.Path = want
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"database":{"retention_months":6}}`,
		`{"database":{"path":"","retention_months":6}}`,
		`{"database":{"path":"/other/x.db","retention_months":6}}`,
	} {
		if w := put(s, body, "application/json"); w.Code != 200 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		if got := s.Config.Get().Database; got.Path != want || got.RetentionMonths != 6 {
			t.Errorf("%s: %+v", body, got)
		}
	}
}
