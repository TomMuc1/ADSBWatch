package web

import (
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The requests of httptest go to example.com: in the tests that is the name of this computer.
func TestMain(m *testing.M) {
	hostname = func() (string, error) { return "example.com", nil }
	os.Exit(m.Run())
}

func TestHostAllowed(t *testing.T) {
	own := []string{"adsb.example.org"}
	for host, want := range map[string]bool{
		"192.168.1.10:8090": true, "192.168.1.10": true, "[fe80::1%25en0]:8090": true, "[2001:db8::1]:8090": true, "[2001:db8::1]": true,
		"localhost:8090": true, "raspberrypi": true, "RaspberryPi:8090": true, "raspberrypi.local:8090": true, "raspberrypi.local.:8090": true,
		"pi.lan": true, "pi.home": true, "pi.internal": true, "pi.home.arpa": true, "pi.localdomain": true, "Pi.Fritz.Box:8090": true,
		"example.com:8090": true, "adsb.example.org": true, "ADSB.example.org.:8090": true, "": true,
		"evil.example": false, "evil.example:8090": false, "local.evil.example": false, "192.168.1.10.evil.example": false, "evillocal.example": false,
		"sub.adsb.example.org": false, "notfritz.box": false, "example.org": false, "evil.example.": false,
	} {
		if got := hostAllowed(host, own); got != want {
			t.Errorf("%q: %v", host, got)
		}
	}
}

// A page of another site whose name points at this computer can neither read nor change anything.
func TestForeignHost(t *testing.T) {
	s := cfgServer(t)
	h := s.Handler()
	do := func(method, path, host, site string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"language":"de"}`))
		r.RemoteAddr, r.Host = "192.168.1.20:1", host
		r.Header.Set("Content-Type", "application/json")
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	before := s.Config.Get().Language
	for _, x := range [][2]string{{"GET", "/"}, {"GET", "/api/config"}, {"PUT", "/api/config"}, {"GET", "/api/backup"}, {"GET", "/api/health"}} {
		w := do(x[0], x[1], "evil.example", "")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "evil.example") || !strings.Contains(w.Body.String(), "http://192.168.1.10:8090") {
			t.Errorf("%s %s: %d %s", x[0], x[1], w.Code, w.Body)
		}
	}
	if s.Config.Get().Language != before {
		t.Error("changed under a foreign name")
	}
	c := s.Config.Get()
	c.Web.Names = []string{"evil.example"}
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	if w := do("GET", "/api/config", "evil.example:8090", "same-origin"); w.Code != 200 {
		t.Errorf("own name: %d", w.Code)
	}
	// Another page may link to ours, but not ask for data.
	if w := do("GET", "/api/config", "192.168.1.10:8090", "cross-site"); w.Code != 403 {
		t.Errorf("cross-site request: %d", w.Code)
	}
	w := do("GET", "/detail.html?id=1", "192.168.1.10:8090", "cross-site")
	if w.Code != 200 || w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Errorf("link: %d %v", w.Code, w.Header())
	}
}

// Under http://<address> browsers send no Sec-Fetch-Site: the page is known from Origin or Referer.
func TestForeignPage(t *testing.T) {
	const host = "192.168.1.10:8090"
	for _, x := range []struct {
		site, origin, referer string
		want                  bool
	}{
		{"", "", "", false}, // curl, or a page that keeps its name back
		{"", "http://192.168.1.10:8090", "", false},
		{"", "", "http://192.168.1.10:8090/settings.html", false},
		{"", "http://raspberrypi.local", "", false}, // a proxy in the home network
		{"", "http://192.168.1.11", "", false},
		{"", "http://adsb.example.org", "", false},
		{"", "https://evil.example", "", true},
		{"", "https://evil.example", "http://192.168.1.10:8090/", true},
		{"", "", "https://evil.example/192.168.1.10:8090", true},
		{"", "http://203.0.113.5", "", true},
		{"", "null", "", true},
		{"same-origin", "https://evil.example", "", false}, // the browser knows better
		{"cross-site", "", "", true},
	} {
		r := httptest.NewRequest("GET", "/api/backup", nil)
		r.Host = host
		for k, v := range map[string]string{"Sec-Fetch-Site": x.site, "Origin": x.origin, "Referer": x.referer} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		if got := foreignPage(r, []string{"adsb.example.org"}); got != x.want {
			t.Errorf("%+v: %v", x, got)
		}
	}
	r := httptest.NewRequest("GET", "/api/config", nil)
	r.RemoteAddr, r.Host = "192.168.1.20:1", host
	r.Header.Set("Referer", "https://evil.example/")
	w := httptest.NewRecorder()
	if cfgServer(t).Handler().ServeHTTP(w, r); w.Code != 403 {
		t.Errorf("request of a foreign page: %d", w.Code)
	}
}

func TestOwnIPv6Network(t *testing.T) {
	defer func(f func() ([]net.Addr, error)) { interfaces = f }(interfaces)
	interfaces = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.10"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("::1"), Mask: net.CIDRMask(128, 128)},
			&net.IPNet{IP: net.ParseIP("2001:db8:1:2:aaaa::1"), Mask: net.CIDRMask(64, 128)}}, nil
	}
	h := newServer().Handler()
	for addr, want := range map[string]int{"[2001:db8:1:2:bbbb::7]:1": 200, "[2001:db8:1:3::7]:1": 403, "[2001:db8::1]:1": 403,
		"[::2]:1": 403, "8.8.8.8:1": 403, "192.168.1.5:1": 200, "garbage": 403} {
		if got := get(h, "/api/health", addr).Code; got != want {
			t.Errorf("%s: %d, want %d", addr, got, want)
		}
	}
}

// Wrong passwords of one device do not lock out another one.
func TestPauseForEachDevice(t *testing.T) {
	s := cfgServer(t)
	if err := s.Config.SetSettingsPassword("test-pass-1"); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	unlock := func(addr, pw string) int {
		r := httptest.NewRequest("POST", "/api/auth/unlock", strings.NewReader(`{"password":"`+pw+`"}`))
		r.RemoteAddr = addr
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < maxFails; i++ { // other ports and other addresses of the same IPv6 network are the same device
		if c := unlock("192.168.1.66:"+string(rune('1'+i)), "wrong-pass"); c != 403 {
			t.Fatal(c)
		}
		if c := unlock("[fd00::"+string(rune('1'+i))+"]:1", "wrong-pass"); c != 403 {
			t.Fatal(c)
		}
	}
	if a, b := unlock("192.168.1.66:9", "test-pass-1"), unlock("[fd00::9]:1", "test-pass-1"); a != 429 || b != 429 {
		t.Errorf("no pause: %d %d", a, b)
	}
	if c := unlock("192.168.1.5:1", "test-pass-1"); c != 200 {
		t.Errorf("another device: %d", c)
	}
}
