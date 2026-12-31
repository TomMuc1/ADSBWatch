package update

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Date(2027, 1, 12, 8, 0, 0, 0, time.UTC)

// checker asks a server that gives answer; asked counts the requests.
func checker(t *testing.T, version string, keys []ed25519.PublicKey, answer http.HandlerFunc) (c *Checker, asked *atomic.Int32, enabled *bool) {
	asked, enabled = new(atomic.Int32), new(bool)
	*enabled = true
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.URL.RawQuery != "" || r.UserAgent() != "ADSBWatch" || r.Header.Get("Cookie") != "" || r.Referer() != "" {
			t.Errorf("sent more than needed: %s %v", r.URL, r.Header)
		}
		answer(w, r)
	}))
	t.Cleanup(s.Close)
	var m Memory
	return &Checker{Version: version, URL: s.URL + "/update.json", Keys: keys, Enabled: func() bool { return *enabled },
		Load: func() Memory { return m }, Save: func(n Memory) { m = n }}, asked, enabled
}

func signed(t *testing.T, version string, key ed25519.PrivateKey) []byte {
	i := example()
	i.Version = version
	b, err := Sign(i, key)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLook(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	_, wrong, _ := ed25519.GenerateKey(nil)
	keys := []ed25519.PublicKey{pub}
	send := func(b []byte) http.HandlerFunc { return func(w http.ResponseWriter, r *http.Request) { w.Write(b) } }
	for _, c := range []struct {
		what   string
		answer http.HandlerFunc
		newer  bool
		err    string
	}{
		{"newer", send(signed(t, "2.1.0", key)), true, ""},
		{"test version of the next", send(signed(t, "2.0.1-test1", key)), true, ""},
		{"the same", send(signed(t, "2.0.0", key)), false, ""},
		{"older", send(signed(t, "1.14.0", key)), false, ""},
		{"a test version of the same", send(signed(t, "2.0.0-test9", key)), false, ""},
		{"wrong signature", send(signed(t, "2.1.0", wrong)), false, "invalid"},
		{"broken", send(signed(t, "2.1.0", key)[:100]), false, "invalid"},
		{"page of a hotspot", send([]byte("<html>Login</html>")), false, "invalid"},
		{"endless", send([]byte(strings.Repeat("x", MaxFile+1))), false, "invalid"},
		{"not there", http.NotFound, false, "HTTP 404"},
		{"redirects for ever", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/again", 302) }, false, "too many"},
		{"cut off", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "5000")
			w.Write([]byte("{"))
		}, false, "unreachable"},
	} {
		k, _, _ := checker(t, "2.0.0", keys, c.answer)
		err := k.Look(context.Background(), t0)
		if text := key2text(err); (c.err == "") != (err == nil) || !strings.Contains(text, c.err) {
			t.Errorf("%s: error %q, want %q", c.what, text, c.err)
		}
		i, ok := k.Newer()
		if ok != c.newer || ok && !Newer(i.Version, "2.0.0") {
			t.Errorf("%s: newer %v (%s)", c.what, ok, i.Version)
		}
		if found, serr := k.State(); serr != err || (found != 0) != (err == nil) || k.Load().Asked != t0.UnixMilli() {
			t.Errorf("%s: state %d %v", c.what, found, serr)
		}
	}
	// What was found before stays when the next search fails; after the update it is not newer any more.
	good := true
	k, _, _ := checker(t, "2.0.0", keys, func(w http.ResponseWriter, r *http.Request) {
		if good {
			w.Write(signed(t, "2.1.0", key))
		} else {
			http.Error(w, "", 500)
		}
	})
	k.Look(context.Background(), t0)
	good = false
	if err := k.Look(context.Background(), t0.Add(time.Hour)); err == nil {
		t.Error("no error")
	}
	if _, ok := k.Newer(); !ok {
		t.Error("forgotten after an error")
	}
	after := &Checker{Version: "2.1.0", Keys: keys, Load: k.Load}
	if _, ok := after.Newer(); ok {
		t.Error("newer than itself")
	}
	// The remembered file is not trusted without its signature.
	forged := &Checker{Version: "2.0.0", Keys: keys, Load: func() Memory { return Memory{File: string(signed(t, "2.1.0", wrong))} }}
	if _, ok := forged.Newer(); ok {
		t.Error("remembered file with a wrong signature is used")
	}
}

// key2text is the English text of an error with its key, which names its kind.
func key2text(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if strings.Contains(s, "not genuine") {
		return "invalid " + s
	}
	return "unreachable " + s
}

func TestNoInternet(t *testing.T) {
	k, _, _ := checker(t, "2.0.0", nil, http.NotFound)
	k.URL = "http://127.0.0.1:1/update.json"
	err := k.Look(context.Background(), t0)
	if err == nil || strings.Contains(err.Error(), "update.json") {
		t.Errorf("%v", err)
	}
}

func TestOnceADay(t *testing.T) {
	k, asked, enabled := checker(t, "2.0.0", nil, http.NotFound)
	run := func(from time.Time, d time.Duration) (at []time.Time) {
		for now := from; now.Before(from.Add(d)); now = now.Add(time.Minute) {
			n := asked.Load()
			k.Tick(context.Background(), now)
			if asked.Load() != n {
				at = append(at, now)
			}
		}
		return at
	}
	at := run(t0, 10*24*time.Hour)
	if len(at) < 9 || len(at) > 10 {
		t.Fatalf("%d requests in 10 days", len(at))
	}
	if d := at[0].Sub(t0); d < 5*time.Minute || d > time.Hour {
		t.Errorf("first request %v after the start", d)
	}
	for i := 1; i < len(at); i++ {
		if d := at[i].Sub(at[i-1]); d < 24*time.Hour || d > 26*time.Hour {
			t.Errorf("%v between two requests", d)
		}
	}
	end := t0.Add(10 * 24 * time.Hour)
	*enabled = false
	if at := run(end, 5*24*time.Hour); len(at) != 0 {
		t.Errorf("switched off: %d requests", len(at))
	}
	*enabled = true
	if at := run(end.Add(-20*24*time.Hour), 2*time.Hour); len(at) != 0 { // before the start: the clock was set back
		t.Errorf("clock set back: %d requests", len(at))
	}
	// Restarted soon after a request, it waits for the next day.
	again := &Checker{Version: "2.0.0", URL: k.URL, Enabled: k.Enabled, Load: func() Memory { return Memory{Asked: t0.UnixMilli()} }, Save: k.Save}
	for m := range 23 * 60 {
		if again.Due(t0.Add(time.Duration(m) * time.Minute)) {
			t.Fatal("asked twice a day after a restart")
		}
	}
	// A program that was built by hand never asks by itself.
	for _, v := range []string{"dev", "0.0.0-dev", "test"} {
		k, asked, _ := checker(t, v, nil, http.NotFound)
		for h := range 100 {
			k.Tick(context.Background(), t0.Add(time.Duration(h)*time.Hour))
		}
		if asked.Load() != 0 {
			t.Errorf("%s: asked", v)
		}
	}
}

func TestNeverBackToHTTP(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("asked without https") }))
	defer plain.Close()
	s := httptest.NewTLSServer(http.RedirectHandler(plain.URL, 302))
	defer s.Close()
	old := client.Transport
	client.Transport = s.Client().Transport
	defer func() { client.Transport = old }()
	if _, err := get(context.Background(), s.URL); err == nil || !strings.Contains(err.Error(), "https") {
		t.Error(err)
	}
}

// Who closes the page while it looks has not looked: no error stays, and the next look is not put off.
func TestLookEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, _, _ := checker(t, "2.0.0", nil, func(w http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() })
	if err := c.Look(ctx, t0); err == nil {
		t.Error("no error")
	}
	if _, err := c.State(); err != nil || c.Load().Asked != 0 {
		t.Errorf("%v, asked %d", err, c.Load().Asked)
	}
}
