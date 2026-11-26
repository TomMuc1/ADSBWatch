package web

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/config"
	"adsbwatch/internal/store"
)

func postBody(s *Server, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return m
}

func TestDBInspect(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	good := filepath.Join(dir, "good.db")
	d, _ := store.Open(good)
	d.SQL.Exec(`INSERT INTO passes(hex) VALUES ('a')`)
	d.Close()
	m := decode(t, postBody(s, "/api/db/inspect", `{"path":"`+good+`"}`))
	f := m["file"].(map[string]interface{})
	if f["exists"] != true || f["valid"] != true || f["passes"] != float64(1) || m["same"] != false || m["current_ok"] != false {
		t.Errorf("existing: %v", m)
	}
	m = decode(t, postBody(s, "/api/db/inspect", `{"path":"`+filepath.Join(dir, "new.db")+`"}`))
	if m["file"].(map[string]interface{})["exists"] != false {
		t.Errorf("new: %v", m)
	}
	m = decode(t, postBody(s, "/api/db/inspect", `{"path":"`+filepath.Join(dir, "nodir", "x.db")+`"}`))
	if m["error"] == nil || m["file"] != nil {
		t.Errorf("missing folder: %v", m)
	}
	if m = decode(t, postBody(s, "/api/db/inspect", `{"path":""}`)); m["same"] != true {
		t.Errorf("default is current: %v", m)
	}
	if w := get(s.Handler(), "/api/db/inspect", "127.0.0.1:1"); w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "/api/db/inspect", strings.NewReader(`{}`))
	r.RemoteAddr = "127.0.0.1:1"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 415 {
		t.Errorf("no content type: %d", w.Code)
	}
}

func TestDBSwitchModes(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	var copied string
	s.DBCopy = func(dst string) error { copied = dst; return os.WriteFile(dst, nil, 0o600) }
	cur := func() string { return s.Config.Get().Database.Path }

	// new: path of a missing file
	p1 := filepath.Join(dir, "a.db")
	if w := postBody(s, "/api/db/switch", `{"path":"`+p1+`","mode":"new"}`); w.Code != 200 || cur() != p1 {
		t.Fatalf("new: %d %s cur=%s", w.Code, w.Body, cur())
	}
	// copy to another missing file
	p2 := filepath.Join(dir, "b.db")
	if w := postBody(s, "/api/db/switch", `{"path":"`+p2+`","mode":"copy"}`); w.Code != 200 || cur() != p2 || copied != p2 {
		t.Fatalf("copy: %d %s", w.Code, w.Body)
	}
	// copy/new onto an existing file is refused, setting unchanged
	for _, mode := range []string{"copy", "new"} {
		if w := postBody(s, "/api/db/switch", `{"path":"`+p2+`x","mode":"`+mode+`"}`); w.Code != 200 { // p2+"x" does not exist yet
			t.Fatal(w.Body)
		}
		s.Config.Update(withPath(s, p2))
		os.WriteFile(p2+"x", []byte("x"), 0o600)
		if w := postBody(s, "/api/db/switch", `{"path":"`+p2+`x","mode":"`+mode+`"}`); w.Code != 409 || cur() != p2 {
			t.Errorf("%s onto existing: %d %s", mode, w.Code, w.Body)
		}
		os.Remove(p2 + "x")
	}
	// use: needs a valid existing database
	good := filepath.Join(dir, "good.db")
	d, _ := store.Open(good)
	d.Close()
	if w := postBody(s, "/api/db/switch", `{"path":"`+good+`","mode":"use"}`); w.Code != 200 || cur() != good {
		t.Fatalf("use: %d %s", w.Code, w.Body)
	}
	junk := filepath.Join(dir, "junk.db")
	os.WriteFile(junk, []byte("kein sqlite, nur Text in einer Datei, lang genug fuer den Test"), 0o600)
	if w := postBody(s, "/api/db/switch", `{"path":"`+junk+`","mode":"use"}`); w.Code != 422 || cur() != good {
		t.Errorf("use junk: %d %s", w.Code, w.Body)
	}
	if w := postBody(s, "/api/db/switch", `{"path":"`+filepath.Join(dir, "none.db")+`","mode":"use"}`); w.Code != 409 {
		t.Errorf("use missing: %d", w.Code)
	}
	// errors: same path, bad mode, copy failure, unwritable folder, relative path
	if w := postBody(s, "/api/db/switch", `{"path":"`+good+`","mode":"use"}`); w.Code != 400 {
		t.Errorf("same path: %d", w.Code)
	}
	if w := postBody(s, "/api/db/switch", `{"path":"`+filepath.Join(dir, "c.db")+`","mode":"zap"}`); w.Code != 400 {
		t.Errorf("bad mode: %d", w.Code)
	}
	s.DBCopy = func(string) error { return errors.New("Datenbank nicht erreichbar") }
	if w := postBody(s, "/api/db/switch", `{"path":"`+filepath.Join(dir, "c.db")+`","mode":"copy"}`); w.Code != 409 || cur() != good || !strings.Contains(w.Body.String(), "nicht erreichbar") {
		t.Errorf("copy failure: %d %s", w.Code, w.Body)
	}
	if w := postBody(s, "/api/db/switch", `{"path":"`+filepath.Join(dir, "nodir", "c.db")+`","mode":"new"}`); w.Code != 422 {
		t.Errorf("no folder: %d", w.Code)
	}
	if w := postBody(s, "/api/db/switch", `{"path":"relativ.db","mode":"new"}`); w.Code != 422 {
		t.Errorf("relative: %d", w.Code)
	}
	// empty path = back to the default location (stored as empty)
	if w := postBody(s, "/api/db/switch", `{"path":"","mode":"new"}`); w.Code != 200 || cur() != "" {
		t.Errorf("default: %d %s cur=%q", w.Code, w.Body, cur())
	}
}

func withPath(s *Server, p string) (c config.Config) {
	c = s.Config.Get()
	c.Database.Path = p
	return
}

func TestDBVolumes(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "Backup"), 0o755)
	os.Mkdir(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, "file.txt"), nil, 0o644)
	os.Symlink("/", filepath.Join(root, "Macintosh HD"))
	os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "Broken"))
	s := cfgServer(t)
	s.VolumesDir = root
	var res struct {
		Root    string
		Volumes []struct {
			Name, Path string
			Writable   bool
		}
	}
	w := get(s.Handler(), "/api/db/volumes", "127.0.0.1:1")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Root != root || len(res.Volumes) != 2 || res.Volumes[0].Name != "Backup" || res.Volumes[1].Name != "Macintosh HD" || !res.Volumes[0].Writable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s.VolumesDir = filepath.Join(root, "nope")
	if w := get(s.Handler(), "/api/db/volumes", "127.0.0.1:1"); !strings.Contains(w.Body.String(), `"volumes":[]`) {
		t.Errorf("missing /Volumes: %s", w.Body)
	}
}
