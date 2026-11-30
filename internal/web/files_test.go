package web

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/reflist"
)

func TestSystemFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "other.db") // the overflight database may have another name
	write := func(name string, size int) {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	defer m.Close()
	s := newServer()
	s.RefList = m
	s.DBStatus = func() DBStatusDTO { return DBStatusDTO{Path: path} }
	files := func() (f dbFiles) {
		t.Helper()
		var j struct{ Files dbFiles }
		if c := getJSON(t, s, "/api/system", &j); c != 200 {
			t.Fatal(c)
		}
		return j.Files
	}
	size := func(f dbFile) int64 {
		if f.Bytes == nil {
			return -1
		}
		return *f.Bytes
	}

	f := files()
	if f.Dir != dir || f.Overflights.Name != "other.db" || f.Aircraft.Name != "aircraft.db" || f.List.Name != "reference.db" ||
		size(f.Overflights) != -1 || size(f.Aircraft) != -1 || size(f.List.dbFile) != -1 || f.List.Loaded || f.List.Entries != 0 {
		t.Errorf("empty folder: %+v", f)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the request must not create files: %v %v", entries, err)
	}

	write("other.db", 100)
	write("other.db-wal", 20)
	write("other.db-shm", 3)
	write("aircraft.db", 7)
	write("reference.db-wal", 5) // without the database itself the file does not exist
	if f = files(); size(f.Overflights) != 123 || size(f.Aircraft) != 7 || size(f.List.dbFile) != -1 {
		t.Errorf("sizes: %d %d %d", size(f.Overflights), size(f.Aircraft), size(f.List.dbFile))
	}
	if err := os.Remove(filepath.Join(dir, "reference.db-wal")); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("POST", "/api/reflist/upload?name=a.csv", strings.NewReader(testList))
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	m.Wait()
	if f = files(); !f.List.Loaded || f.List.Entries != 1 || f.List.TimeMs == 0 || size(f.List.dbFile) <= 0 {
		t.Errorf("with list: %+v %d", f.List, size(f.List.dbFile))
	}
}
