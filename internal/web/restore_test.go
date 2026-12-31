package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
)

// restoreServer lets s restore into dir; the kinds of each restart are noted.
func restoreServer(t *testing.T, s *Server, dir string) (*reflist.Manager, *[][]backup.Kind) {
	t.Helper()
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	t.Cleanup(m.Close)
	restarts := &[][]backup.Kind{}
	s.RefList = m
	s.Paths = func() backup.Paths { return backup.Paths{Settings: dir, DB: filepath.Join(dir, "adsbwatch.db")} }
	s.Restart = func(kinds []backup.Kind, _ bool) { *restarts = append(*restarts, kinds) }
	return m, restarts
}

// again takes back a restart that did not happen, so that the next action can follow.
func again(t *testing.T, s *Server, dir string) {
	t.Helper()
	if err := swap.Marker(dir).Set(swap.None); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*"+swap.TmpSuffix))
	for _, f := range left {
		os.Remove(f)
	}
	s.jobs.finish(s.now(), nil)
}

func TestClearAndRestoreAPI(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	m, restarts := restoreServer(t, s, dir)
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
	clears := map[string]string{"/api/db/clear": "adsbwatch.db", "/api/metricsdb/clear": "metrics.db", "/api/acdb/clear": "aircraft.db"}
	for _, a := range []struct{ path, ct string }{{"/api/db/clear", jsonType}, {"/api/metricsdb/clear", jsonType}, {"/api/acdb/clear", jsonType}, {"/api/backup/restore", rawType}} {
		if w := call("GET", a.path, a.ct, "{}"); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", a.path, w.Code)
		}
		// other web pages cannot start anything without a CORS preflight
		if w := call("POST", a.path, "text/plain", "{}"); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("text %s: %d", a.path, w.Code)
		}
	}
	if len(*restarts) != 0 {
		t.Fatalf("refused requests did something: %v", *restarts)
	}
	for path, file := range clears {
		uploaded(t, s, settingsFile) // what waits must not become a part of it
		w := call("POST", path, jsonType, "{}")
		if w.Code != 200 || decode(t, w)["boot_ms"] != float64(s.Started.UnixMilli()) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		st, err := os.Stat(filepath.Join(dir, file+swap.TmpSuffix))
		if err != nil || st.Size() != 0 || swap.Marker(dir).State() != swap.Ready {
			t.Errorf("%s: not released: %v", path, err)
		}
		// nothing else starts while the service ends
		if w := call("POST", path, jsonType, "{}"); w.Code != http.StatusConflict {
			t.Errorf("%s twice: %d", path, w.Code)
		}
		again(t, s, dir)
	}
	if len(*restarts) != 3 {
		t.Errorf("restarts: %v", *restarts)
	}
	// An error leaves everything as it was, and the next try is possible.
	good := s.Paths
	s.Paths = func() backup.Paths {
		return backup.Paths{Settings: filepath.Join(dir, "missing"), DB: filepath.Join(dir, "adsbwatch.db")}
	}
	if w := call("POST", "/api/db/clear", jsonType, "{}"); w.Code != 500 || len(*restarts) != 3 {
		t.Errorf("not possible: %d %s", w.Code, w.Body)
	}
	s.Paths = good
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}

	// while a list is received, everything is locked
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- m.Upload("a.csv", pr, -1) }()
	pw.Write([]byte("h")) // returns once the upload holds the slot and reads
	for path := range clears {
		if w := call("POST", path, jsonType, "{}"); w.Code != http.StatusConflict {
			t.Errorf("during import %s: %d %s", path, w.Code, w.Body)
		}
	}
	if w := call("POST", "/api/backup/restore", rawType, settingsFile); w.Code != http.StatusConflict {
		t.Errorf("upload during import: %d", w.Code)
	}
	pw.CloseWithError(errors.New("cut"))
	<-done
	m.Wait()
	if w := call("POST", "/api/db/clear", jsonType, "{}"); w.Code != 200 {
		t.Errorf("after the import: %d %s", w.Code, w.Body)
	}
}

type neverEnding struct{}

func (neverEnding) Read(p []byte) (int, error) { return len(p), nil }

// settingsFile is the smallest file that is recognised as a part of a backup.
const settingsFile = `{"receiver":{},"database":{},"zone":{}}`

type uploadAnswer struct {
	OK       bool     `json:"ok"`
	ID       string   `json:"id"`
	Replaces []string `json:"-"` // of the check, like Failed
	Failed   string   `json:"-"`
	Error    string   `json:"error"`
}

// uploaded sends one file and waits until it is checked.
func uploaded(t *testing.T, s *Server, body string) uploadAnswer {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/backup/restore", strings.NewReader(body))
	r.RemoteAddr = "192.168.1.10:1234"
	r.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	a := restoreAnswer(t, w)
	if w.Code != 200 || a.ID == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return checkedUpload(t, s, a)
}

func checkedUpload(t *testing.T, s *Server, a uploadAnswer) uploadAnswer {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		var j struct {
			Token, Error string
			Replaces     []string
		}
		if c := getJSON(t, s, "/api/backup/job?lang=en&token="+a.ID, &j); c != 200 {
			t.Fatal(c)
		}
		if j.Token != "running" {
			a.Replaces, a.Failed = j.Replaces, j.Error
			return a
		}
	}
	t.Fatal("the check does not end")
	return a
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
	m, restarts := restoreServer(t, s, dir)
	var clock sync.Mutex // the check asks for the time in the background
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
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
		a := uploaded(t, s, settingsFile)
		if strings.Join(a.Replaces, ",") != "settings" || a.Failed != "" {
			t.Fatalf("%+v", a)
		}
		return a
	}

	a := one()
	if len(*restarts) != 0 {
		t.Fatal("replaced before the confirmation")
	}
	if w := confirm("apply", "wrong"); w.Code != http.StatusGone {
		t.Errorf("wrong id: %d", w.Code)
	}
	if w := confirm("apply", a.ID); w.Code != 200 || len(*restarts) != 1 || swap.Marker(dir).State() != swap.Ready {
		t.Errorf("apply: %d %s", w.Code, w.Body)
	}
	again(t, s, dir)
	if w := confirm("apply", a.ID); w.Code != http.StatusGone || len(*restarts) != 1 {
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
	clock.Lock()
	now = now.Add(restoreKeep + time.Second)
	clock.Unlock()
	if w := confirm("apply", second.ID); w.Code != http.StatusGone || len(*restarts) != 1 {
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
	if w := confirm("apply", a.ID); w.Code != 200 || len(*restarts) != 2 {
		t.Errorf("after the download: %d %s", w.Code, w.Body)
	}
	again(t, s, dir)

	// "Download backup first" may take longer than an upload is kept: its time starts anew afterwards
	a = one()
	dl := httptest.NewRequest("GET", "/api/backup", nil)
	dl.RemoteAddr = "192.168.1.10:1234"
	s.DBCopy = func(context.Context, string) error {
		if !s.CopiesOnCard() {
			t.Error("copies are being made")
		}
		clock.Lock()
		now = now.Add(2 * restoreKeep)
		clock.Unlock()
		return sqlitedrv.ErrFull // ends the download
	}
	s.ACCopy, s.ACDir = func(context.Context, string) error { return nil }, func() string { return dir }
	h.ServeHTTP(httptest.NewRecorder(), dl)
	if !s.CopiesOnCard() {
		t.Error("the upload waits")
	}
	if w := confirm("apply", a.ID); w.Code != 200 || len(*restarts) != 3 {
		t.Errorf("after a long download: %d %s", w.Code, w.Body)
	}
	again(t, s, dir)
	*restarts = (*restarts)[:2]
	if s.CopiesOnCard() {
		t.Error("nothing is there any more")
	}

	// a file that is no backup is found out by the check, and nothing waits
	bad := uploaded(t, s, "abc")
	if bad.Failed == "" || len(bad.Replaces) != 0 {
		t.Errorf("no backup: %+v", bad)
	}
	if w := confirm("apply", bad.ID); w.Code != http.StatusGone {
		t.Errorf("no backup applied: %d", w.Code)
	}
	empty("no backup")
	// the port stays: the page is open on the one that works here
	a = uploaded(t, s, `{"receiver":{},"database":{},"zone":{},"web":{"port":8123}}`)
	if w := confirm("apply", a.ID); w.Code != 200 || decode(t, w)["port"] != nil {
		t.Errorf("other port: %d %s", w.Code, w.Body)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "config.json"+swap.TmpSuffix)); err != nil || strings.Contains(string(b), "8123") {
		t.Errorf("the port of the backup is taken over: %v", err)
	}
	again(t, s, dir)
	*restarts = (*restarts)[:2]
	// settings that are not valid are refused by the check, before the question
	a = uploaded(t, s, `{"receiver":{},"database":{},"zone":{"radius_km":-1}}`)
	if a.Failed == "" || len(a.Replaces) != 0 || len(*restarts) != 2 {
		t.Errorf("invalid settings: %+v", a)
	}
	empty("invalid settings")

	// several files in one body
	w := upload(fmt.Sprintf("?size=%d&name=a.json&size=3&name=b.db", len(settingsFile)), settingsFile+"abc")
	if a := checkedUpload(t, s, restoreAnswer(t, w)); w.Code != 200 || !strings.Contains(a.Failed, "b.db") {
		t.Errorf("unknown second file: %d %+v", w.Code, a)
	}
	for what, c := range map[string]struct{ query, body, says string }{
		"sum too small": {fmt.Sprintf("?size=%d&name=a.json", len(settingsFile)-1), settingsFile, ""},
		"sum too large": {fmt.Sprintf("?size=%d&name=a.json", len(settingsFile)+1), settingsFile, ""},
		"no name":       {"?size=3", "abc", ""},
		"negative":      {"?size=-1&name=a.db", "abc", ""},
		"wrong type":    {"?size=3&name=a.txt", "abc", "a.txt"},
		"six files":     {strings.Repeat("&size=1&name=a.db", 6)[0:], "abcdef", "6 files"},
		"overflow":      {"?size=9223372036854775807&name=a.db&size=9223372036854775807&name=b.db", "x", ""},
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
	if len(*restarts) != 2 {
		t.Errorf("restarted %v", *restarts)
	}

	// Room is needed for what is sent, a ZIP twice, and 1 GB more; the page asks before it sends.
	check := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/backup/restore/check"+query, nil)
		r.RemoteAddr = "192.168.1.10:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	free := uint64(0)
	s.Free = func(string) (uint64, error) { return free, nil }
	for _, c := range []struct {
		query string
		need  uint64
	}{
		{"?size=6000000000&name=a.db", 6000000000},
		{"?size=6000000000&name=a.zip", 12000000000},
		{"?size=3000000000&name=a.db&size=3000000000&name=b.db", 6000000000},
	} {
		free = backup.SpareBytes + c.need - 1
		if w := check(c.query); w.Code != 422 || !strings.Contains(w.Body.String(), fmt.Sprintf("%d MB free", free>>20)) {
			t.Errorf("%s one byte short: %d %s", c.query, w.Code, w.Body)
		}
		free++
		if w := check(c.query); w.Code != 200 {
			t.Errorf("%s with room: %d %s", c.query, w.Code, w.Body)
		}
	}
	free = 100
	if w := upload(fmt.Sprintf("?size=%d&name=config.json", len(settingsFile)), settingsFile); w.Code != 422 || !strings.Contains(w.Body.String(), "MB needed") {
		t.Errorf("upload without room: %d %s", w.Code, w.Body)
	}
	empty("no room")

	// A connection that ends early leaves nothing.
	s.Free = nil
	r := httptest.NewRequest("POST", "/api/backup/restore?size=100000&name=a.db", io.LimitReader(neverEnding{}, 70000))
	r.ContentLength = 100000
	r.RemoteAddr = "192.168.1.10:1234"
	r.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	m.Wait()
	if rec.Code != 422 {
		t.Errorf("cut off: %d %s", rec.Code, rec.Body)
	}
	empty("cut off")
	// Without a length nobody knows whether there is room.
	r = httptest.NewRequest("POST", "/api/backup/restore", io.LimitReader(neverEnding{}, 100))
	r.ContentLength = -1
	r.RemoteAddr = "192.168.1.10:1234"
	r.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	if h.ServeHTTP(rec, r); rec.Code != 422 {
		t.Errorf("no length: %d %s", rec.Code, rec.Body)
	}
	empty("no length")
}

// A check that takes long is ended by "Cancel" and by the end of the service.
func TestRestoreCheckEnds(t *testing.T) {
	for _, how := range []string{"cancel", "service"} {
		s := cfgServer(t)
		dir := t.TempDir()
		restoreServer(t, s, dir)
		ctx, end := context.WithCancel(context.Background())
		defer end()
		s.Ctx = ctx
		reached, goOn := make(chan bool), make(chan bool)
		upload := smallZip(t)
		n := 0
		s.Free = func(string) (uint64, error) { // asked first for the upload, then by the check
			if n++; n == 2 {
				reached <- true
				<-goOn
			}
			return 1 << 50, nil
		}
		r := httptest.NewRequest("POST", "/api/backup/restore", strings.NewReader(upload))
		r.RemoteAddr = "192.168.1.10:1234"
		r.Header.Set("Content-Type", "application/octet-stream")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		a := restoreAnswer(t, w)
		<-reached
		if j := jobState(t, s, a.ID); j.Running != "restore" || j.Token != "running" {
			t.Errorf("%s: while checking: %+v", how, j)
		}
		if how == "cancel" {
			if w := postBody(s, "/api/backup/restore/cancel", `{"id":"`+a.ID+`"}`); w.Code != 200 {
				t.Error(w.Code)
			}
		} else {
			end()
		}
		close(goOn)
		if a = checkedUpload(t, s, a); !strings.Contains(a.Failed, "cancelled") || len(a.Replaces) != 0 {
			t.Errorf("%s: %+v", how, a)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: left: %v", how, left)
		}
	}
}

func smallZip(t *testing.T) string {
	t.Helper()
	d, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(d.Path)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	f, err := z.Create("adsbwatch.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(data)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// What the exchange at the start has done is told for an hour.
func TestRestoreResult(t *testing.T) {
	s := cfgServer(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	ask := func() *resultDTO {
		t.Helper()
		var j backupJobDTO
		if c := getJSON(t, s, "/api/backup/job?lang=en", &j); c != 200 || j.BootMS != s.Started.UnixMilli() {
			t.Fatal(c, j.BootMS)
		}
		return j.Result
	}
	if r := ask(); r != nil {
		t.Errorf("no restore: %+v", r)
	}
	s.Restored = &backup.Result{Time: now, Kinds: []backup.Kind{backup.KindOverflights}, LimitOff: true}
	if r := ask(); r == nil || r.Error != "" || !r.LimitOff || len(r.Kinds) != 1 || r.TimeMS != now.UnixMilli() {
		t.Errorf("done: %+v", r)
	}
	s.Restored.Err = errors.New("nope")
	if r := ask(); r == nil || r.Error != "nope" {
		t.Errorf("failed: %+v", r)
	}
	now = now.Add(61 * time.Minute)
	if r := ask(); r != nil {
		t.Errorf("after an hour: %+v", r)
	}
}
