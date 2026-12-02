package web

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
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
		a := acdb.New(func() string { return filepath.Join(out, acdb.FileName) }, func() string { return "" }, time.Hour)
		if err := a.Load(); err != nil {
			t.Errorf("aircraft invalid: %v", err)
		}
		a.Close(time.Now())
		if len(want) == 3 {
			l, err := reflist.Open(filepath.Join(out, reflist.FileName))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := l.Lookup("f00001"); !ok {
				t.Error("list: entry missing")
			}
			l.Close()
		}
		noTemp(t, dir)
	}

	check([]string{"adsbwatch.db", "aircraft.db"})
	if err := m.Upload("a.csv", strings.NewReader(testList), int64(len(testList))); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	check([]string{"adsbwatch.db", "aircraft.db", "reference.db"})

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
