package ownreceiver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	ours   = `{"version":"dump1090-aw 1.1.1","refresh":1000}`
	theirs = `{"version":"11.1","refresh":1000}`
)

func write(t *testing.T, dir, version string, at time.Time) {
	t.Helper()
	for name, body := range map[string]string{"receiver.json": version, "aircraft.json": `{"now":1,"messages":1,"aircraft":[]}`} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// server delivers receiver.json with *body, 404 while it is empty.
func server(t *testing.T, body *string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *body == "" || r.URL.Path != "/data/receiver.json" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, *body)
	}))
	t.Cleanup(s.Close)
	return s.URL + "/data/aircraft.json"
}

func TestSource(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	file := "file://" + filepath.Join(dir, "aircraft.json")
	setBody, webBody := theirs, ""
	set, web := server(t, &setBody), server(t, &webBody)
	configured := set
	var calls []string
	s := &Source{configured: func() string { return configured }, dir: dir, web: web,
		changed: func(u string, moved bool) {
			if !moved {
				u = "same"
			}
			calls = append(calls, u)
		}}
	s.start()
	expect := func(what, u string, called ...string) {
		t.Helper()
		if s.URL() != u {
			t.Errorf("%s: %s, want %s", what, s.URL(), u)
		}
		if strings.Join(calls, " ") != strings.Join(called, " ") {
			t.Errorf("%s: calls %v, want %v", what, calls, called)
		}
		calls = nil
	}
	step := func(after time.Duration) { now = now.Add(after); s.step(context.Background(), now) }
	expect("nothing runs here", set)

	write(t, dir, theirs, now)
	step(5 * time.Second)
	expect("dump1090-fa in the same folder", set)
	write(t, dir, ours, now.Add(-time.Minute))
	step(5 * time.Second)
	expect("old file", set)

	write(t, dir, ours, now)
	step(5 * time.Second)
	expect("ours runs, no web server has it", file, file)
	if s.WithoutWeb() {
		t.Error("the address of the settings answers")
	}
	webBody = ours
	write(t, dir, ours, now)
	step(5 * time.Second)
	expect("web server not asked yet", file)
	write(t, dir, ours, now.Add(time.Minute))
	step(time.Minute)
	expect("web server of dump1090-fa", web, web)
	setBody = ours
	write(t, dir, ours, now)
	s.Refresh()
	step(0)
	expect("the address of the settings has our files", set, set)

	// A restart of our receiver changes nothing, a longer break does.
	os.Remove(filepath.Join(dir, "aircraft.json"))
	step(7 * time.Second)
	expect("restart", set)
	if !s.Ours() {
		t.Error("not ours during a restart")
	}
	step(5 * time.Second)
	expect("gone, same address", set, "same")
	write(t, dir, ours, now)
	step(5 * time.Second)
	expect("back, same address", set, "same")
	write(t, dir, strings.Replace(ours, "1.", "2.", 1), now)
	step(5 * time.Second)
	expect("updated", set, "same")
	write(t, dir, theirs, now)
	step(5 * time.Second)
	expect("another one in its place is no restart", set, "same")
	write(t, dir, ours, now)
	step(5 * time.Second)
	expect("ours again", set, "same")
	setBody, webBody = theirs, ""
	s.Refresh()
	step(0)
	expect("file again", file, file)
	os.Remove(filepath.Join(dir, "receiver.json"))
	s.Refresh()
	step(0)
	expect("switched off by us", set, set)

	// Another device keeps its address, whatever runs here.
	write(t, dir, ours, now)
	configured = "http://receiver.example.com/data/aircraft.json"
	step(0)
	expect("another device", configured, configured)
	if s.Ours() {
		t.Error("another device is not ours")
	}
	configured = "http://127.0.0.1:1/data/aircraft.json"
	step(0)
	expect("nothing but ours", file, file)
	if !s.WithoutWeb() {
		t.Error("the address of the settings does not answer")
	}
}

func TestClientReadsFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ours, time.Now())
	r, err := NewClient().Get("file://" + dir + "/receiver.json")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if b, _ := io.ReadAll(r.Body); r.StatusCode != 200 || string(b) != ours {
		t.Errorf("%d %s", r.StatusCode, b)
	}
	if r, err := NewClient().Get("file://" + dir + "/missing.json"); err != nil || r.StatusCode != 404 {
		t.Errorf("missing file: %v %v", r, err)
	}
}

// The device of the receiver must not make the service read a file of this computer.
func TestClientNotSentToFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ours, time.Now())
	to := "file://" + dir + "/receiver.json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			io.WriteString(w, "ok")
			return
		}
		http.Redirect(w, r, to, http.StatusFound)
	}))
	defer srv.Close()
	if r, err := NewClient().Get(srv.URL); err == nil {
		b, _ := io.ReadAll(r.Body)
		t.Errorf("followed to a file: %s", b)
	}
	to = "/ok"
	if r, err := NewClient().Get(srv.URL); err != nil || r.StatusCode != 200 {
		t.Errorf("redirect to http: %v", err)
	}
}

func TestLocalHost(t *testing.T) {
	addrs := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.10"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	for host, want := range map[string]bool{"": true, "localhost": true, "LOCALHOST": true, "127.0.0.1": true, "::1": true,
		"127.1.2.3": true, "192.168.1.10": true, "192.168.1.11": false, "piaware": false, "pi.example.com": false} {
		if got := localHost(host, addrs); got != want {
			t.Errorf("%q: %v", host, got)
		}
	}
	if localHost("192.168.1.10", func() ([]net.Addr, error) { return nil, errors.New("no") }) {
		t.Error("local without a list of addresses")
	}
}
