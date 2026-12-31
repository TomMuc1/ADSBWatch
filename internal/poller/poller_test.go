package poller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/i18n"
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

// beatRun runs a poller whose fetch takes `work`, for `span` on the clock of the test, and returns the gaps between the
// starts.
func beatRun(t *testing.T, interval, work, span time.Duration) (gaps []time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		var last time.Time
		f := func(ctx context.Context) ([]byte, error) {
			if !last.IsZero() {
				gaps = append(gaps, time.Since(last))
			}
			last = time.Now()
			time.Sleep(work)
			return []byte(`{"aircraft":[]}`), nil
		}
		p := New(f, nil)
		p.Interval = interval
		ctx, cancel := context.WithTimeout(context.Background(), span)
		defer cancel()
		p.Run(ctx)
	})
	return gaps
}

func wantGaps(t *testing.T, gaps []time.Duration, n int, want time.Duration) {
	t.Helper()
	if len(gaps) != n {
		t.Errorf("%d gaps, want %d", len(gaps), n)
	}
	for i, g := range gaps {
		if g != want {
			t.Errorf("gap %d: %v, want %v", i, g, want)
		}
	}
}

// A request of 10 ms in a 20 ms beat: waiting a full interval after each answer would give a period of 30 ms.
func TestFixedBeatDoesNotDrift(t *testing.T) {
	wantGaps(t, beatRun(t, 20*time.Millisecond, 10*time.Millisecond, 205*time.Millisecond), 10, 20*time.Millisecond)
}

// A request of 30 ms in a 20 ms beat takes two beats; the next poll is at the third beat (gap 40 ms), never right
// after the answer (gap 30 ms).
func TestSlowRequestSkipsBeatsWithoutCatchUp(t *testing.T) {
	wantGaps(t, beatRun(t, 20*time.Millisecond, 30*time.Millisecond, 410*time.Millisecond), 10, 40*time.Millisecond)
}

// clocked is a poller with a clock of its own and answers made by the test.
func clocked(t *testing.T, answer func() string) (p *Poller, step func(time.Duration)) {
	now := time.Unix(1_800_000_000, 0)
	p = New(func(context.Context) ([]byte, error) { return []byte(answer()), nil }, nil)
	p.Now = func() time.Time { return now }
	return p, func(d time.Duration) { now = now.Add(d); p.iteration(context.Background()) }
}

// A receiver whose data stands still is offline after 30 s, since the last new data.
func TestStandingDataIsOffline(t *testing.T) {
	at := 1000.0
	handled := 0
	p, step := clocked(t, func() string { return fmt.Sprintf(`{"now":%.1f,"messages":5,"aircraft":[{"hex":"aaaaaa"}]}`, at) })
	p.handler = func(*adsb.Snapshot, time.Time) { handled++ }
	step(0)
	first := p.Now()
	step(29 * time.Second)
	if st := p.Status(); !st.Online {
		t.Errorf("offline too early: %+v", st)
	}
	n := handled
	step(time.Second)
	st := p.Status()
	if st.Online || !st.OfflineSince.Equal(first) || i18n.PackedKey(st.LastError) != "err.receiver.stale" || handled != n {
		t.Errorf("standing still: %+v, %d of %d handled", st, handled, n)
	}
	step(time.Minute)
	if p.Status().Online {
		t.Error("online again without new data")
	}
	at = 900 // its clock was set back: that is new, too
	step(time.Second)
	if st := p.Status(); !st.Online || st.LastError != "" || !st.OfflineSince.IsZero() {
		t.Errorf("new data: %+v", st)
	}
	step(20 * time.Second)
	p.SetURL("x")
	at = 0 // an answer without a time says nothing
	step(time.Second)
	step(time.Hour)
	if !p.Status().Online {
		t.Error("offline without a time in the answer")
	}
}

// The fallback is given up when it does not answer any more, and searched again every minute.
func TestFallbackAndBack(t *testing.T) {
	where := "/skyaware/data/aircraft.json"
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != where {
			http.NotFound(w, r)
			return
		}
		n++
		fmt.Fprintf(w, `{"now":%d,"messages":%d,"aircraft":[]}`, 1000+n, n)
	}))
	defer srv.Close()
	set := srv.URL + "/data/aircraft.json"
	p := NewHTTP(set, nil)
	moved := 0
	p.Moved = func() { moved++ }
	hf := p.http
	poll := func(what, path string, online bool, moves int) {
		t.Helper()
		p.iteration(context.Background())
		if st := p.Status(); st.Online != online || st.URL != srv.URL+path || moved != moves {
			t.Errorf("%s: online %v, %s, moved %d", what, st.Online, st.URL, moved)
		}
	}
	poll("found", where, true, 1)
	poll("stays", where, true, 1)
	fallback := where
	where = "/nowhere"
	poll("a short failure", fallback, false, 1)
	where = fallback
	poll("goes on", fallback, true, 1)
	where = "/data/aircraft.json" // the receiver of the settings is back
	poll("gone", fallback, false, 1)
	hf.lost = hf.lost.Add(-giveUpAfter)
	poll("gone for longer", "/data/aircraft.json", false, 2)
	poll("the address of the settings again", "/data/aircraft.json", true, 2)
	where = "/nowhere"
	poll("nothing there", "/data/aircraft.json", false, 2)
	where = "/tar1090/data/aircraft.json"
	poll("not searched again at once", "/data/aircraft.json", false, 2)
	hf.tried = hf.tried.Add(-searchEvery)
	poll("found after a minute", where, true, 3)
}

// A fallback that goes on serving an old file is given up, too.
func TestFallbackStandsStill(t *testing.T) {
	const old = "/skyaware/data/aircraft.json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != old {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"now":1000,"messages":1,"aircraft":[]}`)
	}))
	defer srv.Close()
	set := srv.URL + "/data/aircraft.json"
	p := NewHTTP(set, nil)
	now := time.Now()
	p.Now = func() time.Time { return now }
	p.iteration(context.Background())
	if u := p.Status().URL; u != srv.URL+old {
		t.Fatal(u)
	}
	now = now.Add(StaleAfter)
	p.iteration(context.Background())
	if st := p.Status(); st.Online || st.URL != set {
		t.Errorf("online %v, %s", st.Online, st.URL)
	}
}

// The reason is said for people, the technical message is behind it.
func TestReasons(t *testing.T) {
	code, body, wait := 500, "", time.Duration(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(wait)
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	defer srv.Close()
	check := func(url, want string) {
		t.Helper()
		p := NewHTTP(url, nil)
		p.Timeout = 100 * time.Millisecond
		p.iteration(context.Background())
		if e := p.Status().LastError; i18n.PackedKey(e) != want || want != "" && i18n.Unpack("en", e) == "" {
			t.Errorf("%s: %s, want %s", url, e, want)
		}
	}
	check(srv.URL+"/x", "err.receiver.answer")
	code = 404
	check(srv.URL+"/x", "err.receiver.not_found")
	code, body = 200, "<html>"
	check(srv.URL+"/x", "err.receiver.format")
	wait = 300 * time.Millisecond
	check(srv.URL+"/x", "err.receiver.timeout")
	check("http://127.0.0.1:1/x", "err.receiver.refused")
}

// An answer that is still on its way when the address changes belongs to the receiver before: counted after the
// change it would make a jump of millions of messages.
func TestLateAnswerOfTheOldAddress(t *testing.T) {
	asked, answer := make(chan bool), make(chan bool)
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- true
		<-answer
		io.WriteString(w, `{"now":1700000000,"messages":9000000,"aircraft":[]}`)
	}))
	defer old.Close()
	handled := 0
	p := NewHTTP(old.URL+"/data/aircraft.json", func(*adsb.Snapshot, time.Time) { handled++ })
	done := make(chan bool)
	go func() { p.iteration(context.Background()); close(done) }()
	<-asked
	p.SetURL("http://127.0.0.1:1/data/aircraft.json")
	answer <- true
	<-done
	if handled != 0 || p.Status().Online {
		t.Errorf("handled %d, online %v", handled, p.Status().Online)
	}
}

// The same file read twice is no new data: only the status goes on.
func TestSameFileIsHandledOnce(t *testing.T) {
	at, handled := 1000.0, 0
	p, step := clocked(t, func() string { return fmt.Sprintf(`{"now":%.1f,"messages":5,"aircraft":[{"hex":"aaaaaa"}]}`, at) })
	p.handler = func(*adsb.Snapshot, time.Time) { handled++ }
	step(0)
	step(200 * time.Millisecond)
	if st := p.Status(); handled != 1 || !st.Online || st.Polls != 2 || !st.LastOK.Equal(p.Now()) {
		t.Errorf("handled %d times, %+v", handled, st)
	}
	at++
	step(200 * time.Millisecond)
	p.forget() // another receiver may have the same time
	step(time.Second)
	at = 0 // without a time every answer counts
	step(time.Second)
	step(time.Second)
	if handled != 5 {
		t.Errorf("handled %d times, want 5", handled)
	}
}

// fallbackRig serves one answer per path and has a clock of its own; hf's times are moved by hand.
func fallbackRig(t *testing.T) (p *Poller, files map[string]string, base string, step func(time.Duration)) {
	files = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			io.WriteString(w, b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	p = NewHTTP(srv.URL+"/data/aircraft.json", nil)
	p.Now = func() time.Time { return now }
	return p, files, srv.URL, func(d time.Duration) {
		now = now.Add(d)
		p.http.mu.Lock()
		p.http.tried = p.http.tried.Add(-d)
		if !p.http.lost.IsZero() {
			p.http.lost = p.http.lost.Add(-d)
		}
		p.http.mu.Unlock()
		p.iteration(context.Background())
	}
}

const (
	setPath, skyPath, tarPath = "/data/aircraft.json", "/skyaware/data/aircraft.json", "/tar1090/data/aircraft.json"
	oldFile                   = `{"now":1000,"messages":1,"aircraft":[{"hex":"aaaaaa"}]}`
	page                      = "<html>not found</html>"
)

// An old file that was given up is not taken again before its time changes, nor is the same file at another address.
func TestStandingFallbackIsNotTakenAgain(t *testing.T) {
	p, files, base, step := fallbackRig(t)
	handled := 0
	p.handler = func(*adsb.Snapshot, time.Time) { handled++ }
	files[skyPath], files[tarPath] = oldFile, oldFile
	step(0)
	first := p.Now()
	step(StaleAfter)
	for i := 0; i < 10; i++ {
		if st := p.Status(); st.Online || !st.OfflineSince.Equal(first) || !st.BackSince.IsZero() {
			t.Fatalf("poll %d: %+v, want offline since %v", i, st, first)
		}
		step(20 * time.Second)
	}
	if handled != 1 {
		t.Errorf("the old file was handled %d times", handled)
	}
	files[skyPath] = strings.Replace(oldFile, "1000", "1001", 1)
	step(searchEvery)
	if st := p.Status(); !st.Online || st.URL != base+skyPath {
		t.Errorf("it goes on: %+v", st)
	}
}

// A page with "200" is no aircraft.json.
func TestPageIsNoFallback(t *testing.T) {
	p, files, base, step := fallbackRig(t)
	files[skyPath] = page
	step(0)
	if st := p.Status(); st.Online || st.URL != base+setPath || i18n.PackedKey(st.LastError) != "err.receiver.not_found" {
		t.Errorf("only a page: %+v", st)
	}
	files[tarPath] = oldFile
	step(searchEvery)
	if st := p.Status(); !st.Online || st.URL != base+tarPath {
		t.Errorf("the next one has data: %+v", st)
	}
}

// A fallback that turns into a page is given up like one that does not answer.
func TestFallbackBecomesPage(t *testing.T) {
	p, files, base, step := fallbackRig(t)
	files[skyPath] = oldFile
	step(0)
	files[skyPath], files[setPath] = page, strings.Replace(oldFile, "1000", "2000", 1)
	step(time.Second)
	if st := p.Status(); st.Online || st.URL != base+skyPath {
		t.Errorf("at first it is kept: %+v", st)
	}
	step(giveUpAfter)
	step(time.Second)
	if st := p.Status(); !st.Online || st.URL != base+setPath {
		t.Errorf("the address of the settings again: %+v", st)
	}
}
