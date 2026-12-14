package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/backup"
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
	s.Restore = func(files *backup.Prepared, list func(string) error) error {
		calls = append(calls, fmt.Sprint("restore ", files.Replaces()))
		files.Discard()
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
		{"/api/backup/restore", rawType, settingsFile},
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
	if got := strings.Join(calls, ","); got != "db,metrics,aircraft" {
		t.Errorf("calls: %s", got)
	}
	// an upload alone changes nothing (and there is no list, so clearing the aircraft applies none)
	if changed != 0 {
		t.Errorf("changed %d times", changed)
	}
	s.pending.discard("")
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}

	failWith = store.ErrNoDB
	expect("no database", call("POST", "/api/db/clear", jsonType, "{}"), http.StatusServiceUnavailable)
	failWith = errors.New("nope")
	upload := call("POST", "/api/backup/restore", rawType, settingsFile)
	expect("failing restore", call("POST", "/api/backup/restore/apply", jsonType, `{"id":"`+restoreAnswer(t, upload).ID+`"}`), http.StatusUnprocessableEntity)
	failWith = nil
	s.Free = func(string) (uint64, error) { return 100, nil }
	expect("no space", call("POST", "/api/backup/restore", rawType, settingsFile), http.StatusUnprocessableEntity)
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

// settingsFile is the smallest file that is recognised as a part of a backup.
const settingsFile = `{"receiver":{},"database":{},"zone":{}}`

type uploadAnswer struct {
	OK       bool     `json:"ok"`
	ID       string   `json:"id"`
	Replaces []string `json:"replaces"`
	Error    string   `json:"error"`
}

func restoreAnswer(t *testing.T, w *httptest.ResponseRecorder) uploadAnswer {
	t.Helper()
	var a uploadAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return a
}

// Upload, confirm, cancel: what waits is replaced once, and only with the right id in time.
func TestRestoreAsksFirst(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	t.Cleanup(m.Close)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	s.RefList = m
	s.ACDir = func() string { return dir }
	applied := 0
	s.Restore = func(files *backup.Prepared, list func(string) error) error {
		applied++
		files.Discard()
		return nil
	}
	h := s.Handler()
	call := func(target, contentType, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", target, strings.NewReader(body))
		r.RemoteAddr = "192.168.1.10:1234"
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		m.Wait()
		return w
	}
	upload := func(query, body string) *httptest.ResponseRecorder {
		return call("/api/backup/restore"+query, "application/octet-stream", body)
	}
	confirm := func(what, id string) *httptest.ResponseRecorder {
		return call("/api/backup/restore/"+what, "application/json", `{"id":"`+id+`"}`)
	}
	empty := func(what string) {
		t.Helper()
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: left: %v", what, left)
		}
	}
	one := func() uploadAnswer {
		t.Helper()
		w := upload(fmt.Sprintf("?size=%d&name=config.json", len(settingsFile)), settingsFile)
		a := restoreAnswer(t, w)
		if w.Code != 200 || a.ID == "" || strings.Join(a.Replaces, ",") != "settings" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return a
	}

	a := one()
	if applied != 0 {
		t.Fatal("replaced before the confirmation")
	}
	if w := confirm("apply", "wrong"); w.Code != http.StatusGone {
		t.Errorf("wrong id: %d", w.Code)
	}
	if w := confirm("apply", a.ID); w.Code != 200 || applied != 1 {
		t.Errorf("apply: %d %s", w.Code, w.Body)
	}
	if w := confirm("apply", a.ID); w.Code != http.StatusGone || applied != 1 {
		t.Errorf("apply twice: %d", w.Code)
	}
	empty("apply")

	a = one()
	if w := confirm("cancel", a.ID); w.Code != 200 {
		t.Errorf("cancel: %d", w.Code)
	}
	empty("cancel")
	if w := confirm("apply", a.ID); w.Code != http.StatusGone {
		t.Errorf("after cancel: %d", w.Code)
	}

	first, second := one(), one()
	if w := confirm("apply", first.ID); w.Code != http.StatusGone {
		t.Errorf("replaced upload: %d", w.Code)
	}
	now = now.Add(restoreKeep + time.Second)
	if w := confirm("apply", second.ID); w.Code != http.StatusGone || applied != 1 {
		t.Errorf("expired: %d", w.Code)
	}
	empty("expired")

	// while another job runs, the upload keeps waiting
	a = one()
	if err := s.jobs.start(jobDownload, "", now); err != nil {
		t.Fatal(err)
	}
	if w := confirm("apply", a.ID); w.Code != http.StatusConflict {
		t.Errorf("during a download: %d", w.Code)
	}
	s.jobs.finish(now, nil)
	if w := confirm("apply", a.ID); w.Code != 200 || applied != 2 {
		t.Errorf("after the download: %d %s", w.Code, w.Body)
	}

	// several files in one body
	w := upload(fmt.Sprintf("?size=%d&name=a.json&size=3&name=b.db", len(settingsFile)), settingsFile+"abc")
	if w.Code != 422 || !strings.Contains(w.Body.String(), "b.db") {
		t.Errorf("unknown second file: %d %s", w.Code, w.Body)
	}
	for what, c := range map[string]struct{ query, body, says string }{
		"sum too small": {fmt.Sprintf("?size=%d&name=a.json", len(settingsFile)-1), settingsFile, ""},
		"sum too large": {fmt.Sprintf("?size=%d&name=a.json", len(settingsFile)+1), settingsFile, ""},
		"no name":       {"?size=3", "abc", ""},
		"negative":      {"?size=-1&name=a.db", "abc", ""},
		"wrong type":    {"?size=3&name=a.txt", "abc", "a.txt"},
		"six files":     {strings.Repeat("&size=1&name=a.db", 6)[0:], "abcdef", "6 files"},
		"too big":       {"?size=1073741824&name=a.db&size=1073741824&name=b.db", "x", "2.0 GB? No."},
		"nothing":       {"", "", ""},
	} {
		q := c.query
		if strings.HasPrefix(q, "&") {
			q = "?" + q[1:]
		}
		w := upload(q, c.body)
		if w.Code != 422 || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s: %d %s", what, w.Code, w.Body)
		}
		empty(what)
	}
	if applied != 2 {
		t.Errorf("applied %d", applied)
	}
}
