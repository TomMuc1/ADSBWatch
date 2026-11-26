package poller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/record"
)

func fast(p *Poller) *Poller {
	p.Interval, p.MaxBackoff = time.Millisecond, 4*time.Millisecond
	return p
}

func TestSuccessAndStatus(t *testing.T) {
	var n int
	var got []*adsb.Snapshot
	i := 0
	f := func(ctx context.Context) ([]byte, error) {
		i++
		if i > 3 {
			return nil, record.ErrEnd
		}
		return []byte(`{"now":` + string(rune('0'+i)) + `00,"messages":` + string(rune('0'+i)) + `000,"aircraft":[{"hex":"aaaaaa"}]}`), nil
	}
	p := fast(New(f, func(s *adsb.Snapshot, _ time.Time) { n++; got = append(got, s) }))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := p.Status()
	if n != 3 || !st.Online || st.Failures != 0 || st.MsgPerSec != 10 {
		t.Errorf("n=%d status=%+v", n, st)
	}
}

func TestOfflineBackoffRecovery(t *testing.T) {
	var calls int32
	f := func(ctx context.Context) ([]byte, error) {
		c := atomic.AddInt32(&calls, 1)
		switch {
		case c <= 3:
			return nil, errors.New("boom")
		case c == 4:
			return []byte(`{"aircraft":[]}`), nil
		}
		return nil, record.ErrEnd
	}
	p := fast(New(f, nil))
	p.Now = func() time.Time { return time.Unix(1000, 0) }
	p.Run(context.Background())
	st := p.Status()
	if !st.Online || !st.OfflineSince.IsZero() || st.Failures != 3 || st.LastError != "" {
		t.Errorf("after recovery: %+v", st)
	}
	if d := p.delay(); d != p.Interval {
		t.Errorf("backoff should reset, delay=%v", d)
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	p := fast(New(nil, nil))
	p.fails = 1
	if d := p.delay(); d != 2*time.Millisecond {
		t.Errorf("1 fail: %v", d)
	}
	p.fails = 10
	if d := p.delay(); d != 4*time.Millisecond {
		t.Errorf("cap: %v", d)
	}
}

func TestOfflineStatusWhileFailing(t *testing.T) {
	f := func(ctx context.Context) ([]byte, error) { return nil, errors.New("down") }
	p := fast(New(f, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	st := p.Status()
	if st.Online || st.OfflineSince.IsZero() || st.LastError != "down" || st.Failures == 0 {
		t.Errorf("%+v", st)
	}
}

func TestInvalidJSONCountsAsFailure(t *testing.T) {
	i := 0
	f := func(ctx context.Context) ([]byte, error) {
		i++
		if i > 1 {
			return nil, record.ErrEnd
		}
		return []byte("garbage"), nil
	}
	p := fast(New(f, func(*adsb.Snapshot, time.Time) { t.Error("handler must not run") }))
	p.Run(context.Background())
	if st := p.Status(); st.Online || st.Failures != 1 {
		t.Errorf("%+v", st)
	}
}

func TestPanicInHandlerDoesNotStopLoop(t *testing.T) {
	i, h := 0, 0
	f := func(ctx context.Context) ([]byte, error) {
		i++
		if i > 3 {
			return nil, record.ErrEnd
		}
		return []byte(`{"aircraft":[]}`), nil
	}
	p := fast(New(f, func(*adsb.Snapshot, time.Time) { h++; panic("x") }))
	p.Run(context.Background())
	if h != 3 {
		t.Errorf("handler calls=%d, want 3", h)
	}
}

func TestHTTPFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/skyaware/data/aircraft.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"aircraft":[{"hex":"abc123"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var hex string
	p := NewHTTP(srv.URL+"/data/aircraft.json", func(s *adsb.Snapshot, _ time.Time) { hex = s.Aircraft[0].Hex })
	p.iteration(context.Background())
	if hex != "abc123" || p.Status().URL != srv.URL+"/skyaware/data/aircraft.json" {
		t.Errorf("hex=%q status=%+v", hex, p.Status())
	}
}

func TestHTTPErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	p := NewHTTP(srv.URL, nil)
	p.iteration(context.Background())
	if st := p.Status(); st.Online || st.LastError == "" {
		t.Errorf("%+v", st)
	}
}
