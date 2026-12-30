package web

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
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
	mi, _ := m["metrics"].(map[string]interface{})
	if mi == nil || mi["name"] != "metrics.db" || mi["exists"] != false {
		t.Errorf("metrics without file: %v", m["metrics"])
	}
	md, err := store.OpenMetrics(store.MetricsPath(s.Config.DBPath()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := md.SQL.Exec(`INSERT INTO events(ts, level, message) VALUES (7000, 'info', 'x'), (9000, 'warn', 'y')`); err != nil {
		t.Fatal(err)
	}
	md.Close()
	m = decode(t, get(s.Handler(), "/api/db", "127.0.0.1:1"))
	mi, _ = m["metrics"].(map[string]interface{})
	if mi["valid"] != true || mi["events"] != float64(2) || mi["since_ts"] != float64(7000) || mi["last_ts"] != float64(9000) || mi["size_bytes"] == float64(0) {
		t.Errorf("metrics: %v", mi)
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
		`{"database":{}}`,
		`{"database":{"path":""}}`,
		`{"database":{"path":"/other/x.db"}}`,
	} {
		if w := put(s, body, "application/json"); w.Code != 200 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		if got := s.Config.Get().Database; got.Path != want {
			t.Errorf("%s: %+v", body, got)
		}
	}
	// The size limit is an ordinary setting.
	if w := put(s, `{"database":{"path":"/other/x.db","max_gb":3}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := s.Config.Get().Database; got.Path != want || got.MaxGB != 3 {
		t.Errorf("limit: %+v", got)
	}
}

// limitServer has a database with 100 overflights a day on the last 40 days and a "GB" of a quarter of its size.
func limitServer(t *testing.T) *Server {
	t.Helper()
	s := cfgServer(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	d, err := store.Open(s.Config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.SQL.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 3999)
		INSERT INTO passes(id, hex, first_ts, last_ts) SELECT i+1, printf('%06x', i%500), ?1 + i*864000, ?1 + i*864000 FROM n`,
		now.Add(-40*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`INSERT INTO tracks(pass_id, ts, data) SELECT id, first_ts, randomblob(2000) FROM passes`); err != nil {
		t.Fatal(err)
	}
	used, err := d.Used()
	if err != nil {
		t.Fatal(err)
	}
	old := config.BytesPerGB
	config.BytesPerGB = used / 4
	t.Cleanup(func() { config.BytesPerGB = old })
	s.DB = func() (*store.DB, error) { return d, nil }
	return s
}

// A size limit below the current size is saved only after the question with the right date.
func TestLimitAsksFirst(t *testing.T) {
	s := limitServer(t)
	s.BackupState = &backup.StateFile{Path: filepath.Join(t.TempDir(), backup.StateName)}
	agreed := func(want string) {
		t.Helper()
		if got := s.BackupState.Load().LimitBefore; got != want {
			t.Errorf("agreed to %q, want %q", got, want)
		}
	}
	send := func(body string, code int) string {
		t.Helper()
		w := put(s, body, "application/json")
		if w.Code != code {
			t.Fatalf("%s: %d %s, want %d", body, w.Code, w.Body, code)
		}
		if code != 409 {
			return ""
		}
		return decode(t, w)["delete_before"].(string)
	}
	saved := func(gb int, radius float64) {
		t.Helper()
		if c := s.Config.Get(); c.Database.MaxGB != gb || c.Zone.RadiusKm != radius {
			t.Errorf("saved: %d GB, %v km; want %d, %v", c.Database.MaxGB, c.Zone.RadiusKm, gb, radius)
		}
	}
	send(`{"database":{"max_gb":5}}`, 200) // large enough
	saved(5, 3)
	date := send(`{"database":{"max_gb":2},"zone":{"radius_km":7}}`, 409)
	if day, err := time.Parse("2006-01-02", date); err != nil || day.Before(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) || day.After(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("half of 40 days: %s", date)
	}
	saved(5, 3) // nothing of it
	agreed("")
	if again := send(`{"database":{"max_gb":2},"confirm_delete_before":"2026-01-01"}`, 409); again != date {
		t.Errorf("another date: %s, before %s", again, date)
	}
	send(`{"database":{"max_gb":2},"confirm_delete_before":"yes"}`, 409)
	saved(5, 3)
	// Invalid settings are refused without a question.
	if w := put(s, `{"database":{"max_gb":2},"web":{"port":80}}`, "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), "Web port") {
		t.Errorf("invalid: %d %s", w.Code, w.Body)
	}
	if w := put(s, `{"database":{"max_gb":11}}`, "application/json"); w.Code != 422 {
		t.Errorf("11 GB: %d %s", w.Code, w.Body)
	}
	send(`{"database":{"max_gb":2},"zone":{"radius_km":7},"confirm_delete_before":"`+date+`"}`, 200)
	saved(2, 7)
	agreed(date)
	send(`{"zone":{"radius_km":8}}`, 200) // the limit is as confirmed: no question again
	saved(2, 8)
	agreed(date)
	if lower := send(`{"database":{"max_gb":1}}`, 409); lower <= date {
		t.Errorf("a lower limit deletes more: %s, %s", lower, date)
	}
	send(`{"database":{"max_gb":0}}`, 200)
	saved(0, 8)
	agreed("")
	send(`{"database":{"max_gb":2},"confirm_delete_before":"2026-12-20"}`, 200) // a yes to more than that
	agreed("2026-12-20")
	send(`{"database":{"max_gb":0}}`, 200)

	// Without the database nobody knows what would be deleted.
	db := s.DB
	s.DB = func() (*store.DB, error) { return nil, store.ErrNoDB }
	send(`{"database":{"max_gb":2}}`, 503)
	send(`{"zone":{"radius_km":9}}`, 200)
	saved(0, 9)
	s.DB = db

	// Locked settings stay as they are.
	if err := s.Config.SetSettingsPassword("test-password"); err != nil {
		t.Fatal(err)
	}
	send(`{"database":{"max_gb":2},"confirm_delete_before":"`+date+`"}`, 401)
	saved(0, 9)
}

func TestDBInfoForLimit(t *testing.T) {
	s := limitServer(t)
	m := decode(t, get(s.Handler(), "/api/db", "127.0.0.1:1"))
	used, growth := m["used_bytes"].(float64), m["growth_bytes"].(float64)
	if used <= 0 || used > m["size_bytes"].(float64) || growth < used/40*0.95 || growth > used/40*1.05 {
		t.Errorf("used %v, growth %v", used, growth)
	}
	if m["free_bytes"].(float64) <= 0 || m["total_bytes"].(float64) < m["free_bytes"].(float64) {
		t.Errorf("room: %v", m)
	}
	s.Now = func() time.Time { return time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC) } // 5 days of data
	if _, ok := decode(t, get(s.Handler(), "/api/db", "127.0.0.1:1"))["growth_bytes"]; ok {
		t.Error("growth from less than a week")
	}
}
