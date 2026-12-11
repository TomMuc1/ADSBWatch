package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
)

const testList = "hex;registration;type_code\nf00001;ZZ-AAA;A320\n"

func TestReflistAPI(t *testing.T) {
	dir := t.TempDir()
	cs, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	defer m.Close()
	h := (&Server{Config: cs, RefList: m}).Handler()

	release := make(chan struct{})
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, testList)
	}))
	defer src.Close()

	call := func(method, target, contentType, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.RemoteAddr = "192.168.1.10:1234"
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	expect := func(name string, w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, code)
		}
	}
	state := func() (d reflistDTO) {
		t.Helper()
		w := call("GET", "/api/reflist", "", "")
		expect("state", w, 200)
		if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	const jsonType, rawType = "application/json", "application/octet-stream"

	if d := state(); d.Loaded || d.Origins != nil || d.Job.Running {
		t.Fatalf("empty: %+v", d)
	}
	expect("remove without list", call("POST", "/api/reflist/remove", jsonType, "{}"), 422)
	// other web pages cannot start anything without a CORS preflight
	expect("upload as text", call("POST", "/api/reflist/upload?name=a.csv", "text/plain", testList), 415)
	expect("load as text", call("POST", "/api/reflist/load", "text/plain", `{"urls":["http://example.com"]}`), 415)
	expect("remove as text", call("POST", "/api/reflist/remove", "text/plain", `{}`), 415)

	expect("ftp", call("POST", "/api/reflist/load", jsonType, `{"urls":["ftp://example.com/a.csv"]}`), 422)
	if got := cs.Get().Reflist.URLs; len(got) != 1 || got[0] != config.DefaultReflistURL {
		t.Errorf("rejected address saved: %q", got)
	}

	expect("load", call("POST", "/api/reflist/load", jsonType, `{"urls":["`+src.URL+`/a.csv"]}`), 200)
	if d := state(); !d.Job.Running || d.Job.Phase != reflist.PhaseDownload {
		t.Errorf("running: %+v", d.Job)
	}
	expect("busy load", call("POST", "/api/reflist/load", jsonType, `{"urls":["http://example.com/b.csv"]}`), 409)
	expect("busy upload", call("POST", "/api/reflist/upload?name=a.csv", rawType, testList), 409)
	expect("busy remove", call("POST", "/api/reflist/remove", jsonType, "{}"), 409)
	if got := cs.Get().Reflist.URLs; len(got) != 1 || got[0] != src.URL+"/a.csv" {
		t.Errorf("saved address: %q", got)
	}
	close(release)
	m.Wait()
	if d := state(); !d.Loaded || len(d.Origins) != 1 || d.Entries != 1 || d.Job.Running || d.Job.Error != "" {
		t.Fatalf("loaded: %+v", d)
	}

	expect("upload", call("POST", "/api/reflist/upload?name=mine.csv", rawType, testList), 200)
	m.Wait()
	if d := state(); len(d.Origins) != 1 || d.Origins[0].Source != "mine.csv" {
		t.Fatalf("uploaded: %+v", d)
	}

	expect("broken upload", call("POST", "/api/reflist/upload?name=x.json", rawType, `[{"a":1}]`), 200)
	m.Wait()
	if d := state(); d.Job.Error == "" || len(d.Origins) != 1 || d.Origins[0].Source != "mine.csv" {
		t.Errorf("after broken upload: %+v", d)
	}

	expect("remove", call("POST", "/api/reflist/remove", jsonType, "{}"), 200)
	m.Wait()
	if d := state(); d.Loaded {
		t.Errorf("removed: %+v", d)
	}

	// several addresses
	five := `{"urls":["http://example.com/1","http://example.com/2","http://example.com/3","http://example.com/4"]}`
	expect("four addresses", call("POST", "/api/reflist/load", jsonType, five), 422)
	expect("no address", call("POST", "/api/reflist/load", jsonType, `{"urls":["  "]}`), 422)
	expect("one bad of two", call("POST", "/api/reflist/load", jsonType,
		`{"urls":["`+src.URL+`/a.csv","ftp://example.com/b.csv"]}`), 422)
	expect("two", call("POST", "/api/reflist/load", jsonType,
		`{"urls":["`+src.URL+`/a.csv",""," `+src.URL+`/a.csv "]}`), 200)
	m.Wait()
	if got := cs.Get().Reflist.URLs; len(got) != 2 || got[1] != src.URL+"/a.csv" {
		t.Errorf("saved addresses: %q", got)
	}
	if d := state(); len(d.Origins) != 2 || d.Entries != 1 {
		t.Errorf("two lists: %+v", d)
	}
}

func TestReflistNotAvailable(t *testing.T) {
	h := (&Server{}).Handler()
	r := httptest.NewRequest("GET", "/api/reflist", nil)
	r.RemoteAddr = "127.0.0.1:1"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Errorf("%d", w.Code)
	}
}
