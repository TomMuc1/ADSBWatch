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
