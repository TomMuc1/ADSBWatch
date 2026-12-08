package web

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
)

func TestClearAndRestoreAPI(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	changed := 0
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }, Changed: func(bool) { changed++ }})
	t.Cleanup(m.Close)
	var calls []string
	var failWith error
	s.RefList = m
	s.ACDir = func() string { return dir }
	s.ClearDB = func() error { calls = append(calls, "db"); return failWith }
	s.ClearMetrics = func() error { calls = append(calls, "metrics"); return failWith }
	s.ClearAircraft = func() error { calls = append(calls, "aircraft"); return failWith }
	s.Restore = func(zipPath string, list func(string) error) error {
		b, err := os.ReadFile(zipPath)
		calls = append(calls, "restore "+string(b))
		if err != nil {
			return err
		}
		return failWith
	}
	h := s.Handler()
	const jsonType, rawType = "application/json", "application/octet-stream"
	call := func(method, target, contentType, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.RemoteAddr = "192.168.1.10:1234"
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	expect := func(name string, w *httptest.ResponseRecorder, code int) {
		t.Helper()
		m.Wait()
		if w.Code != code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, code)
		}
	}
	actions := []struct{ path, ct, body string }{
		{"/api/db/clear", jsonType, "{}"},
		{"/api/metricsdb/clear", jsonType, "{}"},
		{"/api/acdb/clear", jsonType, "{}"},
		{"/api/backup/restore", rawType, "zip"},
	}
	for _, a := range actions {
		expect("GET "+a.path, call("GET", a.path, a.ct, a.body), http.StatusMethodNotAllowed)
		// other web pages cannot start anything without a CORS preflight
		expect("text "+a.path, call("POST", a.path, "text/plain", a.body), http.StatusUnsupportedMediaType)
	}
	if len(calls) != 0 {
		t.Fatalf("refused requests did something: %v", calls)
	}
	for _, a := range actions {
		expect(a.path, call("POST", a.path, a.ct, a.body), 200)
	}
	if got := strings.Join(calls, ","); got != "db,metrics,aircraft,restore zip" {
		t.Errorf("calls: %s", got)
	}
	// only the restore applies the list (there is none, so clearing the aircraft does not)
	if changed != 1 {
		t.Errorf("changed %d times", changed)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}

	failWith = store.ErrNoDB
	expect("no database", call("POST", "/api/db/clear", jsonType, "{}"), http.StatusServiceUnavailable)
	failWith = errors.New("nope")
	expect("failing restore", call("POST", "/api/backup/restore", rawType, "zip"), http.StatusUnprocessableEntity)
	failWith = nil
	s.Free = func(string) (uint64, error) { return 100, nil }
	expect("no space", call("POST", "/api/backup/restore", rawType, "zip"), http.StatusUnprocessableEntity)
	s.Free = nil

	// while a list is received, everything is locked, and the other way round
	calls = nil
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- m.Upload("a.csv", pr, -1) }()
	pw.Write([]byte("h")) // returns once the upload holds the slot and reads
	for _, a := range actions {
		w := call("POST", a.path, a.ct, a.body)
		if w.Code != http.StatusConflict {
			t.Errorf("during import %s: %d %s", a.path, w.Code, w.Body)
		}
	}
	if len(calls) != 0 {
		t.Errorf("done during import: %v", calls)
	}
	pw.CloseWithError(errors.New("cut"))
	<-done
	m.Wait()
	s.ClearDB = func() error {
		if err := m.Remove(); !errors.Is(err, reflist.ErrBusy) {
			t.Errorf("remove during clear: %v", err)
		}
		return nil
	}
	expect("clear", call("POST", "/api/db/clear", jsonType, "{}"), 200)
}
