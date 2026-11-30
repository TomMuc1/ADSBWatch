package poller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSetURLAndIntervalLive(t *testing.T) {
	var a, b int32
	body := `{"now":1,"messages":1,"aircraft":[]}`
	sa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&a, 1); w.Write([]byte(body)) }))
	sb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&b, 1); w.Write([]byte(body)) }))
	defer sa.Close()
	defer sb.Close()
	p := NewHTTP(sa.URL+"/data/aircraft.json", nil)
	p.SetInterval(20 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	time.Sleep(150 * time.Millisecond)
	if atomic.LoadInt32(&a) < 2 {
		t.Fatalf("server A polled %d times", a)
	}
	p.SetURL(sb.URL + "/data/aircraft.json")
	time.Sleep(150 * time.Millisecond)
	if atomic.LoadInt32(&b) < 2 {
		t.Errorf("server B polled %d times after SetURL", b)
	}
	if got := p.Status().URL; got != sb.URL+"/data/aircraft.json" {
		t.Errorf("status URL %s", got)
	}
}

// Another receiver has its own message counter: the difference to the old one is no rate,
// nor is that to an answer of the old address arriving after the change.
func TestAddressChangeRestartsMessageRate(t *testing.T) {
	var next string
	var during func()
	p := New(func(context.Context) ([]byte, error) {
		if during != nil {
			during()
		}
		return []byte(next), nil
	}, nil)
	p.setURL = func(string) {}
	poll := func(body string) float64 {
		next = body
		p.iteration(context.Background())
		return p.Status().MsgPerSec
	}
	poll(`{"now":100,"messages":1000,"aircraft":[]}`)
	if r := poll(`{"now":101,"messages":1010,"aircraft":[]}`); r != 10 {
		t.Fatalf("rate %v", r)
	}
	during = func() { p.SetURL("b") }
	if r := poll(`{"now":102,"messages":1020,"aircraft":[]}`); r != 0 {
		t.Errorf("rate %v from the old address", r)
	}
	during = nil
	if r := poll(`{"now":103,"messages":9000000,"aircraft":[]}`); r != 0 {
		t.Errorf("rate %v over two receivers", r)
	}
	if p.Status().RateKnown {
		t.Error("rate known after one answer of the new address")
	}
	if r := poll(`{"now":104,"messages":9000020,"aircraft":[]}`); r != 20 || !p.Status().RateKnown {
		t.Errorf("rate %v", r)
	}
}
