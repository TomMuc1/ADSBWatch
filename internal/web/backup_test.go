package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/store"
)

// dlServer is a server with a real overflight and aircraft database in one folder.
func dlServer(t *testing.T) (*Server, string) {
	s := cfgServer(t)
	dbPath := s.Config.DBPath()
	dir := filepath.Dir(dbPath)
	wr := store.NewWriter(func() string { return dbPath })
	if err := wr.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { wr.Close(time.Now()) })
	ac := acdb.New(func() string { return filepath.Join(dir, acdb.FileName) }, func() string { return "" }, time.Hour)
	if err := ac.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ac.Close(time.Now()) })
	s.DBCopy = func(ctx context.Context, dst string) error { return wr.CopyTo(ctx, dst, time.Now()) }
	s.MetricsCopy = func(ctx context.Context, dst string) error { return wr.CopyMetricsTo(ctx, dst) }
	s.ACCopy = func(ctx context.Context, dst string) error { return ac.CopyTo(ctx, dst, time.Now()) }
	s.ACDir = ac.Dir
	s.Now = func() time.Time { return time.Date(2026, 11, 26, 9, 5, 0, 0, time.UTC) }
	return s, dir
}

func noTemp(t *testing.T, dir string) {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "*.dl.tmp*"))
	if len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

// unzip writes all entries of a ZIP into a new folder and returns it with the entry names.
func unzip(t *testing.T, body []byte) (string, []string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var names []string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f.Name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, f.Name)
	}
	sort.Strings(names)
	return dir, names
}

func TestBackup(t *testing.T) {
	s, dir := dlServer(t)
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	t.Cleanup(m.Close)
	s.RefCopy = m.CopyTo

	check := func(want []string) {
		t.Helper()
		w := get(s.Handler(), "/api/backup", "127.0.0.1:1")
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="adsbwatch_backup_2026-11-26_1005.zip"` {
			t.Errorf("disposition: %s", cd)
		}
		out, names := unzip(t, w.Body.Bytes())
		if strings.Join(names, " ") != strings.Join(want, " ") {
			t.Fatalf("entries %v, want %v", names, want)
		}
		if fi := store.Inspect(filepath.Join(out, "adsbwatch.db")); !fi.Valid {
			t.Errorf("overflights invalid: %+v", fi)
		}
		if mi := store.InspectMetrics(filepath.Join(out, "metrics.db")); !mi.Valid {
			t.Errorf("metrics.db invalid: %+v", mi)
		}
		a := acdb.New(func() string { return filepath.Join(out, acdb.FileName) }, func() string { return "" }, time.Hour)
		if err := a.Load(); err != nil {
			t.Errorf("aircraft invalid: %v", err)
		}
		a.Close(time.Now())
		if len(want) == 5 {
			l, err := reflist.Open(filepath.Join(out, reflist.FileName))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := l.Lookup("f00001"); !ok {
				t.Error("list: entry missing")
			}
			l.Close()
		}
		var cfg map[string]interface{}
		b, err := os.ReadFile(filepath.Join(out, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			t.Fatalf("config.json: %v", err)
		}
		if pw, ok := cfg["mail_password"]; !ok || pw != "" || strings.Contains(string(b), "geheim") {
			t.Errorf("password in backup: %v %v", pw, ok)
		}
		noTemp(t, dir)
	}

	if err := s.Config.Change(func(_ *config.Config, pw *string) error { *pw = "geheim"; return nil }); err != nil {
		t.Fatal(err)
	}
	check([]string{"adsbwatch.db", "aircraft.db", "config.json", "metrics.db"})
	if err := m.Upload("a.csv", strings.NewReader(testList), int64(len(testList))); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	check([]string{"adsbwatch.db", "aircraft.db", "config.json", "metrics.db", "reference.db"})

	// a copy that does not fit on the card: an error answer, nothing left behind
	s.RefCopy = func(dst string) error {
		os.WriteFile(dst, []byte("half"), 0o600)
		return sqlitedrv.ErrFull
	}
	w := get(s.Handler(), "/api/backup", "127.0.0.1:1")
	if w.Code != 409 || w.Header().Get("Content-Disposition") != "" {
		t.Errorf("copy error: %d %s", w.Code, w.Body)
	}
	noTemp(t, dir)

	if w := postBody(s, "/api/backup", `{}`); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
}

func TestBackupWithoutDatabases(t *testing.T) {
	s := cfgServer(t)
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestBackupReminder(t *testing.T) {
	s, dir := dlServer(t)
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	path := filepath.Join(dir, backup.StateName)
	s.BackupState = &backup.StateFile{Path: path}
	want := func(what, state string, days int) { // days -1 = never downloaded
		t.Helper()
		var r reminderDTO
		if c := getJSON(t, s, "/api/backup/reminder", &r); c != 200 {
			t.Fatalf("%s: %d", what, c)
		}
		got := -1
		if r.Days != nil {
			got = *r.Days
		}
		if r.State != state || got != days || (r.LastDownload == nil) != (days < 0) {
			t.Errorf("%s: %s, %d days, last %v; want %s, %d", what, r.State, got, r.LastDownload, state, days)
		}
	}
	later := func(days int) { now = now.AddDate(0, 0, days) }
	damage := func(text string) {
		t.Helper()
		if err := s.BackupState.Update(func(st *backup.State) { st.SetDamage(backup.KindOverflights, text) }); err != nil {
			t.Fatal(err)
		}
	}

	want("a missing file starts now", "none", -1)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	later(29)
	want("29 days", "none", -1)
	later(1)
	want("30 days", "due", -1)
	// only headers: nothing is remembered
	req := httptest.NewRequest("HEAD", "/api/backup", nil)
	req.RemoteAddr = "127.0.0.1:1"
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	want("after HEAD", "due", -1)
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 200 {
		t.Fatalf("download: %d", w.Code)
	}
	want("after the download", "ok", 0)
	later(29)
	want("29 days after it", "ok", 29)
	damage("x")
	want("damaged", "damaged", 29)
	later(5)
	want("damaged and due", "damaged", 34)
	damage("")
	want("due", "due", 34)
	if w := postBody(s, "/api/backup/reminder/dismiss", `{}`); w.Code != 404 && w.Code != 405 {
		t.Errorf("dismiss still answers: %d", w.Code)
	}
}
