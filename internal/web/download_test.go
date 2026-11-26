package web

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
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

func TestDownloadCurrentDatabases(t *testing.T) {
	s, dir := dlServer(t)
	for name, want := range map[string][2]string{
		"adsbwatch.db": {"adsbwatch-current-20261126-1005.zip", filepath.Base(s.Config.DBPath())},
		"aircraft.db":  {"aircraft-current-20261126-1005.zip", acdb.FileName},
	} {
		w := get(s.Handler(), "/api/download/"+name, "127.0.0.1:1")
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="`+want[0]+`"` {
			t.Errorf("%s: %s", name, cd)
		}
		body := w.Body.Bytes()
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(zr.File) != 1 || zr.File[0].Name != want[1] {
			t.Fatalf("%s: %+v", name, zr.File)
		}
		rc, _ := zr.File[0].Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
			t.Errorf("%s: not a SQLite file", name)
		}
		// the copy opens as a valid database
		p := filepath.Join(t.TempDir(), want[1])
		os.WriteFile(p, data, 0o600)
		if name == "adsbwatch.db" {
			if fi := store.Inspect(p); !fi.Valid {
				t.Errorf("copy invalid: %+v", fi)
			}
		}
		noTemp(t, dir)
	}
}

func TestDownloadArchivesAndBackups(t *testing.T) {
	s, dir := dlServer(t)
	os.WriteFile(filepath.Join(dir, "adsbwatch-20261101-0800.zip"), []byte("archive"), 0o600)
	os.WriteFile(filepath.Join(dir, "adsbwatch-20261102-0800.db"), []byte("packing"), 0o600)
	os.WriteFile(filepath.Join(dir, "adsbwatch-20261102-0800.zip.part"), []byte("p"), 0o600)
	os.WriteFile(filepath.Join(dir, "aircraft-20261124-1115.zip"), []byte("backup"), 0o600)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"secret":1}`), 0o600)
	for name, want := range map[string]string{"adsbwatch-20261101-0800.zip": "archive", "aircraft-20261124-1115.zip": "backup"} {
		w := get(s.Handler(), "/api/download/"+name, "127.0.0.1:1")
		if w.Code != 200 || w.Body.String() != want || !strings.Contains(w.Header().Get("Content-Disposition"), name) {
			t.Errorf("%s: %d %q", name, w.Code, w.Body)
		}
	}
	// Called directly: names that are not in a listing → 404, never a file from disk.
	for _, p := range []string{"../config.json", "config.json", "%2e%2e%2fconfig.json", "..%2fconfig.json",
		"adsbwatch-x.zip", "adsbwatch-20261102-0800.db", "adsbwatch-20261102-0800.zip.part", "",
		"sub/adsbwatch-20261101-0800.zip", "./adsbwatch-20261101-0800.zip"} {
		r := httptest.NewRequest("GET", "/api/download/x", nil)
		r.URL.Path = "/api/download/" + p
		w := httptest.NewRecorder()
		s.download(w, r)
		if w.Code != 404 || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%q: %d %s", p, w.Code, w.Body)
		}
	}
	// Through the full handler as well (the mux may redirect, but never serves the file).
	for _, p := range []string{"/api/download/../config.json", "/api/download/%2e%2e%2fconfig.json", "/api/download/..%2fconfig.json", "/api/download/config.json"} {
		w := get(s.Handler(), p, "127.0.0.1:1")
		if w.Code == 200 || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	if w := postBody(s, "/api/download/adsbwatch.db", `{}`); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
	noTemp(t, dir)
}

func TestDownloadWithoutDatabase(t *testing.T) {
	s := cfgServer(t)
	for _, n := range []string{"adsbwatch.db", "aircraft.db"} {
		if w := get(s.Handler(), "/api/download/"+n, "127.0.0.1:1"); w.Code != 404 {
			t.Errorf("%s: %d", n, w.Code)
		}
	}
	s.DBCopy = func(dst string) error { return store.ErrNoDB }
	w := get(s.Handler(), "/api/download/adsbwatch.db", "127.0.0.1:1")
	if w.Code != 409 {
		t.Errorf("copy error: %d %s", w.Code, w.Body)
	}
	noTemp(t, filepath.Dir(s.Config.DBPath()))
}

func TestACDBListsBackups(t *testing.T) {
	s, dir := dlServer(t)
	s.ACStats = func() acdb.Stats { return acdb.Stats{Total: 1, OK: true} }
	os.WriteFile(filepath.Join(dir, "aircraft-20261124-1115.zip"), []byte("backup"), 0o600)
	m := decode(t, get(s.Handler(), "/api/acdb", "127.0.0.1:1"))
	b, _ := m["backups"].([]interface{})
	if m["total"] != float64(1) || len(b) != 1 || b[0].(map[string]interface{})["name"] != "aircraft-20261124-1115.zip" {
		t.Errorf("%v", m)
	}
}
