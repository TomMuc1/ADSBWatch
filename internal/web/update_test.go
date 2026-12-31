package web

import (
	"bufio"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/store"
	"adsbwatch/internal/update"
)

func TestUpdateAPI(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	file, err := update.Sign(update.Info{Version: "2.1.0", Date: "2027-01-12", Size: 18 << 20, SHA256: strings.Repeat("ab", 32), Unpacked: 1,
		News: map[string][]string{"en": {"new", "<b>"}, "de": {"neu", "<b>"}}, Schemas: map[string]int{"adsbwatch.db": 18}}, key)
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked++; w.Write(file) }))
	defer web.Close()
	var m update.Memory
	s := newServer()
	if s.Config, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	look := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		return authPost(s, "/api/update", `{"action":"look"}`, cookie)
	}
	if w := get(s.Handler(), "/api/update", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("without checker: %d", w.Code)
	}
	s.Update = &update.Checker{Version: "2.0.0", Schemas: map[string]int{"adsbwatch.db": 17}, URL: web.URL, Keys: []ed25519.PublicKey{pub},
		Enabled: func() bool { return false }, Load: func() update.Memory { return m }, Save: func(n update.Memory) { m = n }}
	if w := look(nil); w.Code != 400 || asked != 0 { // Version "test"
		t.Errorf("a version built by hand: %d", w.Code)
	}
	s.Version = "2.0.0"
	state := func(q string) (d updateDTO) {
		w := get(s.Handler(), "/api/update"+q, "127.0.0.1:1")
		if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
			t.Fatal(w.Code, w.Body, err)
		}
		return d
	}
	if d := state(""); d.New != nil || d.FoundMS != 0 || !d.Possible || d.Version != "2.0.0" || asked != 0 {
		t.Errorf("before: %+v", d)
	}
	for _, body := range []string{`{}`, `{"action":"install"}`} {
		if w := authPost(s, "/api/update", body, nil); w.Code != 400 || asked != 0 {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	if w := look(nil); w.Code != 200 || asked != 1 {
		t.Fatal(w.Code, w.Body)
	}
	d := state("?lang=de")
	if d.New == nil || d.New.Version != "2.1.0" || d.New.News[0] != "neu" || !d.New.Converts || d.FoundMS == 0 {
		t.Fatalf("%+v", d)
	}
	if !strings.Contains(d.New.Command, strings.Repeat("ab", 32)+"  adsbwatch_pi_2.1.0.tar.gz") {
		t.Error(d.New.Command)
	}
	if n := state("?lang=it").New.News[0]; n != "new" {
		t.Errorf("Italian news: %q", n)
	}
	if w := get(s.Handler(), "/api/warnings", "127.0.0.1:1"); !strings.Contains(w.Body.String(), `"new_version":"2.1.0"`) {
		t.Error(w.Body)
	}
	file = []byte("<html>")
	look(nil)
	if d := state("?lang=de"); d.New == nil || !strings.Contains(d.Error, "nicht echt") {
		t.Errorf("after an error: %+v", d)
	}
	// With a password: reading is open, searching is not.
	if w := authPost(s, "/api/auth/password", `{"password":"secret1"}`, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := look(nil); w.Code != 401 || asked != 2 {
		t.Errorf("locked: %d, asked %d times", w.Code, asked)
	}
	if state("").New == nil {
		t.Error("locked: reading does not work")
	}
}

func TestUpdateButton(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	file, err := update.Sign(update.Info{Version: "2.1.0", Date: "2027-01-12", Size: 18 << 20, SHA256: strings.Repeat("ab", 32), Unpacked: 39 << 20,
		News: map[string][]string{"en": {"new"}}, Schemas: map[string]int{"adsbwatch.db": 17}}, key)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "upd") // the path of a socket must be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s := cfgServer(t)
	now := time.Now()
	s.Now = func() time.Time { return now }
	s.Version = "2.0.0"
	s.UpdateDir = filepath.Join(dir, "progress")
	os.Mkdir(s.UpdateDir, 0o755)
	s.Update = &update.Checker{Version: "2.0.0", Schemas: map[string]int{"adsbwatch.db": 17}, Keys: []ed25519.PublicKey{pub},
		Enabled: func() bool { return false }, Load: func() update.Memory { return update.Memory{File: string(file)} }, Save: func(update.Memory) {}}
	s.OwnReceiver = ownreceiver.NewControl(dir)
	restoreServer(t, s, t.TempDir())
	state := func() (d updateDTO) {
		t.Helper()
		w := send(s, "GET", "/api/update", "", "", nil)
		if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
			t.Fatal(w.Code, w.Body, err)
		}
		return d
	}
	post := func(body string) int { return authPost(s, "/api/update", body, nil).Code }
	const install = `{"action":"install","version":"2.1.0"}`
	if d := state(); d.Button || d.New == nil || post(install) != 400 { // e.g. on a Mac
		t.Errorf("without a helper: %+v", d)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "adsbwatch_receiver.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var mu sync.Mutex
	var lines []string
	answer := `{"ok":true}`
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			mu.Lock()
			lines = append(lines, strings.TrimSpace(line))
			fmt.Fprintln(c, answer)
			mu.Unlock()
			c.Close()
		}
	}()
	asked := func() string {
		mu.Lock()
		defer mu.Unlock()
		a := strings.Join(lines, "|")
		lines = nil
		return a
	}
	if d := state(); !d.Button || d.Blocked != "" || d.Job != nil || d.New.Converts {
		t.Errorf("%+v", d)
	}
	blocked := func(what, want string) {
		t.Helper()
		if d := state(); !strings.Contains(d.Blocked, want) || post(install) != 409 || asked() != "" {
			t.Errorf("%s: %q", what, d.Blocked)
		}
	}
	s.UpdateFree = func() (uint64, error) { return 100 << 20, nil }
	blocked("space", "100 MB are free, 146 MB")
	s.UpdateFree = func() (uint64, error) { return 1 << 40, nil }
	s.jobs.start(jobDownload, "", now)
	blocked("backup", "backup")
	s.jobs.finish(now, nil)
	c, _ := s.RefList.Claim()
	blocked("list", "aircraft list")
	c.Finish(false)
	s.Work = func() (bool, bool) { return true, false }
	blocked("conversion", "converted")
	s.Work = func() (bool, bool) { return false, true }
	s.Jobs = func() []store.Job { return []store.Job{{Kind: store.JobDeleting}} }
	blocked("deleting", "smaller")
	s.Jobs = nil
	jobs := filepath.Join(dir, "adsbwatch_receiver")
	os.Mkdir(jobs, 0o755)
	os.WriteFile(filepath.Join(jobs, "job.json"), []byte(`{"action":"enable","started_ms":1,"running":true}`), 0o644)
	blocked("receiver", "receiver is being changed")
	os.Remove(filepath.Join(jobs, "job.json"))
	for _, body := range []string{`{"action":"install"}`, `{"action":"install","version":"2.2.0"}`, `{"action":"install","version":"2.1.0;id"}`} {
		if c := post(body); c != 409 || asked() != "" {
			t.Errorf("%s: %d", body, c)
		}
	}
	mu.Lock()
	answer = `{"error":"failed"}`
	mu.Unlock()
	if c := post(install); c != 409 || state().Job != nil {
		t.Errorf("the helper refuses: %d", c)
	}
	asked()
	mu.Lock()
	answer = `{"ok":true}`
	mu.Unlock()

	// Two clicks at the same time start one update; both pages see it, before it has told anything.
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c := post(install); c != 200 {
				t.Errorf("click: %d", c)
			}
		}()
	}
	wg.Wait()
	if a := asked(); a != "self_update 2.1.0" {
		t.Errorf("asked %q", a)
	}
	if d := state(); d.Job == nil || !d.Job.Running || d.Job.Step != "loading" || d.Job.Version != "2.1.0" || d.Blocked != "" {
		t.Errorf("after the click: %+v", d.Job)
	}
	for _, path := range []string{"/api/backup/restore", "/api/db/clear", "/api/reflist/load"} {
		if w := authPost(s, path, `{}`, nil); w.Code != 409 || !strings.Contains(w.Body.String(), "being updated") {
			t.Errorf("%s during an update: %d %s", path, w.Code, w.Body)
		}
	}
	if post(`{"action":"cancel"}`) != 200 || asked() != "self_update_cancel" {
		t.Error("cancel")
	}
	start := now
	now = now.Add(updateSoon + time.Second)
	if d := state(); d.Job == nil || d.Job.Running || !strings.Contains(d.Job.Error, "could not be started") {
		t.Errorf("never began: %+v", d.Job)
	}
	progress := func(p update.Progress) {
		p.Version, p.From, p.StartedMS = "2.1.0", "2.0.0", start.UnixMilli()+500
		b, _ := json.Marshal(p)
		os.WriteFile(filepath.Join(s.UpdateDir, "progress.json"), b, 0o644)
	}
	progress(update.Progress{Step: update.StepLoading, Done: 5, Total: 10})
	if j := state().Job; j == nil || !j.Running || j.Done != 5 || j.Total != 10 || j.ElapsedMS != now.UnixMilli()-start.UnixMilli()-500 {
		t.Errorf("loading: %+v", j)
	}
	end := now.UnixMilli()
	progress(update.Progress{Step: update.StepRestarting, EndedMS: end, Result: update.ResultBack, Error: i18n.PackKey("err.update.back"), Output: "log"})
	if j := state().Job; j == nil || j.Running || j.Result != "back" || !strings.Contains(j.Error, "is back") || j.Output != "log" {
		t.Errorf("back: %+v", j)
	}
	progress(update.Progress{Step: update.StepLoading, EndedMS: end, Result: update.ResultCancelled})
	if j := state().Job; j != nil {
		t.Errorf("cancelled: %+v", j)
	}
	progress(update.Progress{Step: update.StepRestarting, EndedMS: end, Result: update.ResultSilent, Error: i18n.PackKey("err.update.silent"), Output: "log"})
	s.Version = "2.1.0" // it runs after all
	if j := state().Job; j == nil || j.Result != "done" || j.Error != "" || j.Output != "" {
		t.Errorf("late answer: %+v", j)
	}
	s.Version = "2.2.0"
	if j := state().Job; j != nil {
		t.Errorf("another version since: %+v", j)
	}
	s.Version = "2.1.0"
	now = now.Add(keepUpdate + time.Minute)
	if j := state().Job; j != nil {
		t.Errorf("the next day: %+v", j)
	}
	now = time.UnixMilli(end)

	// With a password: the state can be read, without what the installer said; nothing can be started or cancelled.
	s.Version = "2.0.0"
	progress(update.Progress{Step: update.StepInstalling, EndedMS: end, Result: update.ResultFailed, Error: i18n.PackKey("err.update.installer"), Output: "secret"})
	if w := authPost(s, "/api/auth/password", `{"password":"secret1"}`, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if post(install) != 401 || post(`{"action":"cancel"}`) != 401 || asked() != "" {
		t.Error("locked: started or cancelled")
	}
	if j := state().Job; j == nil || j.Output != "" || j.Error == "" {
		t.Errorf("locked: %+v", j)
	}
}
