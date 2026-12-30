package poller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"adsbwatch/internal/adsb"
)

func TestSourceDetection(t *testing.T) {
	const plain = `{"now":1,"aircraft":[{"hex":"f00001"}]}`
	body := plain
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/data/") || strings.HasPrefix(r.URL.Path, "/tar1090/") {
			w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := NewHTTP(srv.URL+"/data/aircraft.json", nil)
	if s := p.Status().Source; s != "" {
		t.Errorf("before the first poll: %q", s)
	}
	p.iteration(context.Background())
	if s := p.Status().Source; s != adsb.SourceDump1090 {
		t.Errorf("plain data: %q", s)
	}
	body = `{"now":2,"aircraft":[{"hex":"f00001","r":"ZZ-ABC"}]}`
	p.iteration(context.Background())
	if s := p.Status().Source; s != adsb.SourceReadsb {
		t.Errorf("readsb data: %q", s)
	}
	// once detected, readsb stays, even if a later document shows no readsb key
	body = plain
	p.iteration(context.Background())
	if s := p.Status().Source; s != adsb.SourceReadsb {
		t.Errorf("readsb not remembered: %q", s)
	}
	// a new address starts the detection again
	p.SetURL(srv.URL + "/data/aircraft.json?new")
	p.iteration(context.Background())
	if s := p.Status().Source; s != adsb.SourceDump1090 {
		t.Errorf("after new address: %q", s)
	}
	// a tar1090 address means readsb, even without readsb fields
	p.SetURL(srv.URL + "/tar1090/data/aircraft.json")
	if s := p.Status().Source; s != "" {
		t.Errorf("after address change: %q", s)
	}
	p.iteration(context.Background())
	if s := p.Status().Source; s != adsb.SourceReadsb {
		t.Errorf("tar1090 path: %q", s)
	}
}

func TestFallbackFindsTar1090(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tar1090/data/aircraft.json" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"aircraft":[]}`))
	}))
	defer srv.Close()
	p := NewHTTP(srv.URL+"/data/aircraft.json", nil)
	p.iteration(context.Background())
	st := p.Status()
	if !st.Online || st.URL != srv.URL+"/tar1090/data/aircraft.json" || st.Source != adsb.SourceReadsb {
		t.Errorf("%+v", st)
	}
}

// While our receiver restarts, the web server has no file of it. Another address must not
// take over then: it could be another program.
func TestExactAddressIsKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tar1090/data/aircraft.json" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"now":1,"messages":1,"aircraft":[]}`))
	}))
	defer srv.Close()
	u := srv.URL + "/data/aircraft.json"
	exact := true
	p := NewHTTP(u, nil)
	p.Exact = func() bool { return exact }
	p.iteration(context.Background())
	if st := p.Status(); st.Online || st.URL != u {
		t.Errorf("exact: %+v", st)
	}
	exact = false
	p.iteration(context.Background())
	if st := p.Status(); !st.Online || st.URL == u {
		t.Errorf("not exact: %+v", st)
	}
}
