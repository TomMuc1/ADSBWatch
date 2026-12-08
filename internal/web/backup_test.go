package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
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
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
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
	s.DBCopy = func(dst string) error { return wr.CopyTo(dst, time.Now()) }
	s.MetricsCopy = func(dst string) error { return wr.CopyMetricsTo(dst, time.Now()) }
	s.ACCopy = func(dst string) error { return ac.CopyTo(dst, time.Now()) }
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
		if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="adsbwatch-backup-2026-11-26-1005.zip"` {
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

	if err := s.Config.SetMailPassword("geheim"); err != nil {
		t.Fatal(err)
	}
	check([]string{"adsbwatch.db", "aircraft.db", "config.json", "metrics.db"})
	if err := m.Upload("a.csv", strings.NewReader(testList), int64(len(testList))); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	check([]string{"adsbwatch.db", "aircraft.db", "config.json", "metrics.db", "reference.db"})

	// a copy that fails: an error answer, nothing left behind
	s.RefCopy = func(dst string) error {
		os.WriteFile(dst, []byte("half"), 0o600)
		return errors.New("broken")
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
	type reply struct {
		Due          bool
		Days         *int
		LastDownload *int64 `json:"last_download"`
		Auto         struct {
			Enabled bool
			Count   int
			Error   string
		}
	}
	read := func() reply {
		t.Helper()
		var r reply
		if c := getJSON(t, s, "/api/backup/reminder", &r); c != 200 {
			t.Fatalf("%d", c)
		}
		return r
	}
	later := func(days int) { now = now.AddDate(0, 0, days) }

	// a missing file starts now
	if r := read(); r.Due || r.Days != nil || r.LastDownload != nil || r.Auto.Enabled {
		t.Errorf("first: %+v", r)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	later(29)
	if read().Due {
		t.Error("due after 29 days")
	}
	later(1)
	if !read().Due {
		t.Error("not due after 30 days")
	}
	if w := postBody(s, "/api/backup/reminder/dismiss", `{}`); w.Code != 200 {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body)
	}
	later(29)
	if r := read(); r.Due || r.Days != nil {
		t.Errorf("after dismiss: %+v", r)
	}
	later(1)
	if !read().Due {
		t.Error("not due 30 days after dismiss")
	}
	// only headers: nothing is remembered
	req := httptest.NewRequest("HEAD", "/api/backup", nil)
	req.RemoteAddr = "127.0.0.1:1"
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if r := read(); !r.Due || r.LastDownload != nil {
		t.Errorf("after HEAD: %+v", r)
	}
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 200 {
		t.Fatalf("download: %d", w.Code)
	}
	if r := read(); r.Due || r.Days == nil || *r.Days != 0 || r.LastDownload == nil {
		t.Errorf("after download: %+v", r)
	}
	later(34)
	if r := read(); !r.Due || r.Days == nil || *r.Days != 34 {
		t.Errorf("34 days: %+v", r)
	}

	s.BackupDir = t.TempDir()
	os.WriteFile(filepath.Join(s.BackupDir, "adsbwatch-weekly-2026-10-01.zip"), []byte("zip"), 0o600)
	if err := s.BackupState.Update(func(st *backup.State) {
		st.AutoError = i18n.PackKey("err.autobackup.no_space", "free", 5)
	}); err != nil {
		t.Fatal(err)
	}
	if r := read(); !r.Auto.Enabled || r.Auto.Count != 1 || !strings.Contains(r.Auto.Error, "5 MB") {
		t.Errorf("auto: %+v", r.Auto)
	}
}
