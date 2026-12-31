package web

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/reflist"
)

func TestOwnReceiverAPI(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "own") // the path of a socket must be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s := cfgServer(t)
	get := func() string { return send(s, "GET", "/api/receiver", "", "", nil).Body.String() }
	if b := get(); !strings.Contains(b, `"available":false,"local":true`) {
		t.Errorf("without a helper: %s", b)
	}
	s.OwnReceiver = ownreceiver.NewControl(dir)
	if w := authPost(s, "/api/receiver", `{"action":"enable"}`, nil); w.Code != 404 {
		t.Errorf("without a helper: %d", w.Code)
	}

	l, err := net.Listen("unix", filepath.Join(dir, "adsbwatch_receiver.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	started := ""
	var inUse atomic.Bool
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			if line == "status\n" && inUse.Load() {
				fmt.Fprintln(c, `{"installed":"1.2.0","in_use":"dump1090-aw","connectors":"other.example.com,30004,beast_out"}`)
			} else if line == "status\n" {
				fmt.Fprintln(c, `{"installed":"","ready":"1.1.1","in_use":"dump1090-fa","previous":"dump1090-fa","extra_options":"--secret","possible":false,"reason":"check","text":"in use by x"}`)
			} else if started != "" {
				fmt.Fprintln(c, `{"error":"busy"}`)
			} else {
				started = strings.TrimSpace(line)
				fmt.Fprintln(c, `{"ok":true}`)
			}
			c.Close()
		}
	}()
	jobs := filepath.Join(dir, "adsbwatch_receiver")
	os.Mkdir(jobs, 0o755)
	os.WriteFile(filepath.Join(jobs, "job.json"), []byte(fmt.Sprintf(`{"action":"enable","started_ms":%d,"running":true,"code":null}`, time.Now().UnixMilli()-5000)), 0o644)
	os.WriteFile(filepath.Join(jobs, "job.log"), []byte("Switching ..."), 0o644)
	b := get()
	for _, want := range []string{`"available":true`, `"ready":"1.1.1"`, `"text":"in use by x"`, `"running":true`, `"output":"Switching ..."`, `"49.6"`, `"no_aircraft_data":false`} {
		if !strings.Contains(b, want) {
			t.Errorf("lacks %s: %s", want, b)
		}
	}

	for body, code := range map[string]int{`{"action":"reboot"}`: 400, `{"action":"gain","gain":"50"}`: 400, `{"action":"location"}`: 400, `x`: 400} {
		if w := authPost(s, "/api/receiver", body, nil); w.Code != code || started != "" {
			t.Errorf("%s: %d, started %q", body, w.Code, started)
		}
	}
	if w := send(s, "POST", "/api/receiver", "text/plain", `{"action":"enable"}`, nil); w.Code != 415 {
		t.Errorf("another content type: %d", w.Code)
	}
	if w := put(s, `{"receiver":{"url":"http://receiver.example.com/data/aircraft.json"}}`, "application/json"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := authPost(s, "/api/receiver", `{"action":"enable"}`, nil); w.Code != 409 || started != "" || !strings.Contains(get(), `"local":false`) {
		t.Errorf("address of another device: %d", w.Code)
	}
	put(s, `{"receiver":{"url":"http://localhost:8080/data/aircraft.json"}}`, "application/json")
	if w := authPost(s, "/api/receiver", `{"action":"enable"}`, nil); w.Code != 200 || started != "enable" {
		t.Errorf("enable: %d %s, started %q", w.Code, w.Body, started)
	}
	if w := authPost(s, "/api/receiver", `{"action":"disable"}`, nil); w.Code != 409 || !strings.Contains(w.Body.String(), "being changed") {
		t.Errorf("busy: %d %s", w.Code, w.Body)
	}

	// Targets: addresses stay in the settings, and nothing about them is shown while another receiver is in use.
	if w := put(s, `{"push":[{"name":"n","enabled":true,"host":"target.example.com","port":30004}]}`, "application/json"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if b := get(); strings.Contains(b, `"push"`) {
		t.Errorf("targets of another receiver: %s", b)
	}
	inUse.Store(true)
	s.OwnReceiver = ownreceiver.NewControl(dir) // forgets the state
	if b := get(); !strings.Contains(b, `"push":{"possible":true,"needs":"1.2.0","targets":[{"state":"applying","rate":0}]}`) || strings.Contains(b, "example.com") {
		t.Errorf("a target: %s", b)
	}
	if w := put(s, `{"push":[{"enabled":true,"host":"a b","port":0}]}`, "application/json"); w.Code != 422 || !strings.Contains(w.Body.String(), `["push.0.host","push.0.port"]`) {
		t.Errorf("a bad target: %d %s", w.Code, w.Body)
	}

	// Without a list and with nothing but our receiver, a hint says so.
	m := reflist.NewManager(reflist.Options{Dir: func() string { return dir }})
	defer m.Close()
	s.RefList, s.WithoutWeb = m, func() bool { return true }
	if b := get(); !strings.Contains(b, `"no_aircraft_data":true`) {
		t.Errorf("no hint: %s", b)
	}

	if b := send(s, "GET", "/api/config", "", "", nil).Body.String(); !strings.Contains(b, "target.example.com") {
		t.Errorf("settings without the target: %s", b)
	}
	inUse.Store(false)
	s.OwnReceiver = ownreceiver.NewControl(dir)

	// Locked: the state stays readable, without what names programs and settings.
	if w := authPost(s, "/api/auth/password", `{"password":"test-pass-1"}`, nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	b = get()
	if strings.Contains(b, "in use by") || strings.Contains(b, "--secret") || strings.Contains(b, "Switching") || !strings.Contains(b, `"in_use":"dump1090-fa"`) {
		t.Errorf("locked: %s", b)
	}
	if b := send(s, "GET", "/api/config", "", "", nil).Body.String(); strings.Contains(b, "target.example.com") {
		t.Errorf("locked settings name the target: %s", b)
	}
	if w := authPost(s, "/api/receiver", `{"action":"enable"}`, nil); w.Code != 401 {
		t.Errorf("locked: %d", w.Code)
	}
}
