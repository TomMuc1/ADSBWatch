package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/sqlitedrv"
)

type jobReply struct {
	Running   string
	StartedMS int64 `json:"started_ms"`
	Token     string
	Error     string
}

func jobState(t *testing.T, s *Server, token string) jobReply {
	t.Helper()
	var r jobReply
	if c := getJSON(t, s, "/api/backup/job?lang=en&token="+token, &r); c != 200 {
		t.Fatalf("job: %d", c)
	}
	return r
}

// brokenWriter fails every write of the body, like a browser that went away.
type brokenWriter struct{ *httptest.ResponseRecorder }

func (b brokenWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

// serve runs one request; a panic of the handler (http.ErrAbortHandler) is returned.
func serve(h http.Handler, w http.ResponseWriter, method, target, contentType, body string) (panicked interface{}) {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1"
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	defer func() { panicked = recover() }()
	h.ServeHTTP(w, r)
	return nil
}

func TestBackupJobOneAtATime(t *testing.T) {
	s, dir := dlServer(t)
	m, restarts := restoreServer(t, s, dir)
	h := s.Handler()

	// the first download waits inside the copy of the overflights
	copyDB := s.DBCopy
	entered, release := make(chan struct{}), make(chan struct{})
	s.DBCopy = func(ctx context.Context, dst string) error {
		entered <- struct{}{}
		<-release
		return copyDB(ctx, dst)
	}
	first := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		serve(h, first, "GET", "/api/backup?token=first1", "", "")
		close(finished)
	}()
	<-entered

	r := jobState(t, s, "first1")
	if r.Running != "download" || r.Token != "running" || r.StartedMS != s.now().UnixMilli() {
		t.Errorf("while running: %+v", r)
	}
	// a second download, also from another tab or device
	second := httptest.NewRecorder()
	serve(h, second, "GET", "/api/backup?lang=en&token=second2", "", "")
	if second.Code != 409 || !strings.Contains(second.Body.String(), "Already running") {
		t.Errorf("second download: %d %s", second.Code, second.Body)
	}
	if r := jobState(t, s, "second2"); r.Token != "failed" || !strings.Contains(r.Error, "Already running") {
		t.Errorf("second token: %+v", r)
	}
	// without a token it is refused as well
	if w := get(h, "/api/backup", "127.0.0.1:1"); w.Code != 409 {
		t.Errorf("download without token: %d", w.Code)
	}
	// a restore meanwhile
	w := httptest.NewRecorder()
	serve(h, w, "POST", "/api/backup/restore?lang=de", "application/octet-stream", settingsFile)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "Läuft bereits") || !strings.Contains(w.Body.String(), `"ok":false`) {
		t.Errorf("restore while downloading: %d %s", w.Code, w.Body)
	}
	// only headers do not take the slot
	if w := httptest.NewRecorder(); serve(h, w, "HEAD", "/api/backup", "", "") != nil || w.Code != 200 {
		t.Errorf("HEAD: %d", w.Code)
	}

	close(release)
	<-finished
	if first.Code != 200 || first.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("first download: %d %s", first.Code, first.Body)
	}
	if r := jobState(t, s, "first1"); r.Running != "" || r.StartedMS != 0 || r.Token != "done" || r.Error != "" {
		t.Errorf("after the download: %+v", r)
	}
	if r := jobState(t, s, "never3"); r.Token != "unknown" {
		t.Errorf("unknown token: %+v", r)
	}
	s.DBCopy = copyDB

	// free again: a restore; a download may run between the upload and the confirmation
	id := uploaded(t, s, settingsFile).ID
	if w := get(h, "/api/backup?token=between", "127.0.0.1:1"); w.Code != 200 {
		t.Errorf("download before the confirmation: %d", w.Code)
	}
	if w := postBody(s, "/api/backup/restore/apply", `{"id":"`+id+`"}`); w.Code != 200 || len(*restarts) != 1 {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	m.Wait()
	// from now on the service is ending
	if r := jobState(t, s, ""); r.Running != "restore" || r.Token != "unknown" {
		t.Errorf("while restarting: %+v", r)
	}
	if w := get(h, "/api/backup?token=during5", "127.0.0.1:1"); w.Code != 409 {
		t.Errorf("download while restarting: %d", w.Code)
	}
	noTemp(t, dir)
}

func TestBackupJobFreedAfterFailures(t *testing.T) {
	s, dir := dlServer(t)
	h := s.Handler()

	// the copy does not fit on the card (what cannot be read is left out: TestBackupWithoutUnreadable)
	copyDB := s.DBCopy
	s.DBCopy = func(context.Context, string) error { return sqlitedrv.ErrFull }
	if w := get(h, "/api/backup?token=fail1", "127.0.0.1:1"); w.Code != 409 {
		t.Errorf("copy error: %d", w.Code)
	}
	if r := jobState(t, s, "fail1"); r.Running != "" || r.Token != "failed" || !strings.Contains(r.Error, sqlitedrv.ErrFull.Error()) {
		t.Errorf("after copy error: %+v", r)
	}
	s.DBCopy = copyDB

	// the browser goes away while the ZIP is sent
	p := serve(h, brokenWriter{httptest.NewRecorder()}, "GET", "/api/backup?token=cut2", "", "")
	if p != http.ErrAbortHandler {
		t.Errorf("broken connection: panic %v", p)
	}
	if r := jobState(t, s, "cut2"); r.Running != "" || r.Token != "failed" || r.Error != "The download was interrupted." {
		t.Errorf("after broken connection: %+v", r)
	}
	noTemp(t, dir)

	// a panic inside the copy frees the slot as well
	s.DBCopy = func(context.Context, string) error { panic("boom") }
	if p := serve(h, httptest.NewRecorder(), "GET", "/api/backup?token=boom3", "", ""); p != "boom" {
		t.Errorf("panic: %v", p)
	}
	if r := jobState(t, s, "boom3"); r.Running != "" || r.Token != "failed" {
		t.Errorf("after panic: %+v", r)
	}
	s.DBCopy = copyDB

	if w := get(h, "/api/backup?token=ok4", "127.0.0.1:1"); w.Code != 200 {
		t.Errorf("download after the failures: %d %s", w.Code, w.Body)
	}
	if r := jobState(t, s, "ok4"); r.Token != "done" {
		t.Errorf("ok4: %+v", r)
	}
}

func TestBackupJobTokens(t *testing.T) {
	s, _ := dlServer(t)
	h := s.Handler()
	for _, tok := range []string{"a-b", "ä", strings.Repeat("x", 41), "a%20b"} {
		if w := get(h, "/api/backup?token="+tok, "127.0.0.1:1"); w.Code != 400 {
			t.Errorf("download token %q: %d", tok, w.Code)
		}
		if w := get(h, "/api/backup/job?token="+tok, "127.0.0.1:1"); w.Code != 400 {
			t.Errorf("job token %q: %d", tok, w.Code)
		}
	}
	if w := get(h, "/api/backup?token="+strings.Repeat("x", 40), "127.0.0.1:1"); w.Code != 200 {
		t.Errorf("40 characters: %d", w.Code)
	}
	if w := postBody(s, "/api/backup/job", `{}`); w.Code != 405 {
		t.Errorf("POST job: %d", w.Code)
	}

	// without databases a token fails instead of staying unknown
	s2 := cfgServer(t)
	if w := get(s2.Handler(), "/api/backup?token=none1", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("without databases: %d", w.Code)
	}
	if r := jobState(t, s2, "none1"); r.Token != "failed" || r.Error == "" {
		t.Errorf("without databases: %+v", r)
	}
}

func TestBackupJobResultsExpire(t *testing.T) {
	var j backupJobs
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	tok := func(i int) string { return fmt.Sprintf("t%d", i) }
	for i := 0; i < 25; i++ {
		if err := j.start(jobDownload, tok(i), t0); err != nil {
			t.Fatal(err)
		}
		j.finish(t0.Add(time.Duration(i)*time.Minute), nil)
	}
	now := t0.Add(25 * time.Minute)
	for i := 0; i < 25; i++ {
		want := "done"
		if i < 5 {
			want = "unknown" // only the newest 20 are kept
		}
		if got := j.state(tok(i), "en", now).Token; got != want {
			t.Errorf("%s: %s, want %s", tok(i), got, want)
		}
	}
	// t5 finished at 0:05, t6 at 0:06: one hour later t5 is still there, a minute after that gone
	if got := j.state(tok(5), "en", t0.Add(65*time.Minute)).Token; got != "done" {
		t.Errorf("t5 after 1 h: %s", got)
	}
	if got := j.state(tok(5), "en", t0.Add(66*time.Minute)).Token; got != "unknown" {
		t.Errorf("t5 after 1 h 1 min: %s", got)
	}
	if got := j.state(tok(6), "en", t0.Add(66*time.Minute)).Token; got != "done" {
		t.Errorf("t6: %s", got)
	}
	// a token used again starts afresh
	if err := j.start(jobDownload, tok(24), now); err != nil {
		t.Fatal(err)
	}
	if got := j.state(tok(24), "en", now).Token; got != "running" {
		t.Errorf("reused: %s", got)
	}
	j.finish(now, errBusy)
	if r := j.state(tok(24), "en", now); r.Token != "failed" || r.Running != "" {
		t.Errorf("reused failed: %+v", r)
	}
}

// A browser that goes away while the copies are made, or the end of the service, stops them at once.
func TestBackupStoppedWhileCopying(t *testing.T) {
	s, dir := dlServer(t)
	ctx, end := context.WithCancel(context.Background())
	s.MetricsCopy = func(ctx context.Context, dst string) error {
		end()
		<-ctx.Done()
		return ctx.Err()
	}
	s.ACCopy = func(context.Context, string) error { t.Error("went on"); return nil }
	r := httptest.NewRequest("GET", "/api/backup?token=gone1", nil).WithContext(ctx)
	r.RemoteAddr = "127.0.0.1:1"
	p := func() (p any) {
		defer func() { p = recover() }()
		s.Handler().ServeHTTP(httptest.NewRecorder(), r)
		return nil
	}()
	if p != http.ErrAbortHandler {
		t.Errorf("an answer without a backup: %v", p)
	}
	if r := jobState(t, s, "gone1"); r.Running != "" || r.Token != "failed" {
		t.Errorf("%+v", r)
	}
	noTemp(t, dir)
}

// The copy of the aircraft list is the last one and does not notice the end.
func TestBackupStoppedDuringTheLastCopy(t *testing.T) {
	s, dir := dlServer(t)
	ctx, end := context.WithCancel(context.Background())
	s.RefCopy = func(dst string) error {
		end()
		return os.WriteFile(dst, []byte("list"), 0o600)
	}
	r := httptest.NewRequest("GET", "/api/backup", nil).WithContext(ctx)
	r.RemoteAddr = "127.0.0.1:1"
	func() {
		defer func() { recover() }()
		s.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}()
	noTemp(t, dir)
}
