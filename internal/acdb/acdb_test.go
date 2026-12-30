package acdb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCountryFromHex(t *testing.T) {
	for hex, want := range map[string]string{"3c65d4": "DE", "4bb0e8": "TR", "a1b2c3": "US", "4840D6": "NL", "ffffff": "", "xyz": "",
		"4d2535": "MT", "0402a1": "ET", "899123": "TW", "500501": "SM", "060123": "MU", "e84001": "EC", "e8c0ff": "PE", "0ac123": "CO",
		"e94fff": "BO", "e95000": "", "0ddddd": "VE", "c88123": "FJ"} {
		if got := CountryFromHex(hex); got != want {
			t.Errorf("%s: %q want %q", hex, got, want)
		}
	}
}

func TestBaseFromReceiverURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:8080/data/aircraft.json": "http://192.168.1.10:8080/db/",
		"http://pi/skyaware/data/aircraft.json?x=1":   "http://pi/skyaware/db/",
		"http://pi:8080/aircraft.json":                "http://pi:8080/db/",
		"nonsense":                                    "",
	} {
		if got := BaseFromReceiverURL(in); got != want {
			t.Errorf("%s: %q want %q", in, got, want)
		}
	}
}

// piaware serves testdata/ as /db/ and counts requests per path.
func piaware(t *testing.T, hits *sync.Map) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			c, _ := hits.LoadOrStore(r.URL.Path, new(int32))
			atomic.AddInt32(c.(*int32), 1)
		}
		name := filepath.Base(r.URL.Path)
		if name == "icao_aircraft_types.json" || name == "3C.json" || name == "4.json" || name == "4B.json" {
			http.ServeFile(w, r, filepath.Join("testdata", name))
			return
		}
		http.NotFound(w, r)
	}))
}

func newLookup(t *testing.T, base string, dir string) *Lookup {
	l := New(func() string { return filepath.Join(dir, FileName) }, func() string { return base }, time.Hour)
	l.gap = time.Millisecond
	l.Start()
	return l
}

func waitStatus(t *testing.T, l *Lookup, hex string) Info {
	t.Helper()
	for i := 0; i < 400; i++ {
		if in := l.Get(hex); in.Status != "" {
			return in
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no result for %s", hex)
	return Info{}
}

func TestLookupFoundDeeperUnknownAndRestart(t *testing.T) {
	var hits sync.Map
	srv := piaware(t, &hits)
	defer srv.Close()
	dir := t.TempDir()
	l := newLookup(t, srv.URL+"/db/", dir)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	if in := l.Get("3C01C3"); in.Status != "" || in.Country != "DE" {
		t.Fatalf("first answer must be empty but know the country: %+v", in)
	}
	in := waitStatus(t, l, "3c01c3") // level 1 missing (404) → level 2 file 3C.json
	if in.Status != "ok" || in.TypeCode != "E190" || in.ICAODesc != "L2J" || in.WTC != "M" || in.Country != "DE" {
		t.Fatalf("%+v", in)
	}
	deep := waitStatus(t, l, "4bb0e8") // 4.json lists children → 4B.json, richer entry
	if deep.Registration != "TC-JJA" || deep.TypeDesc != "AIRBUS A-320" || deep.Operator != "Test Air" || deep.Country != "TR" {
		t.Fatalf("%+v", deep)
	}
	if un := waitStatus(t, l, "3cffff"); un.Status != "unknown" || un.TypeCode != "" {
		t.Fatalf("%+v", un)
	}
	// prefix files are cached: one request for 3C.json although two aircraft were looked up
	if c, ok := hits.Load("/db/3C.json"); !ok || atomic.LoadInt32(c.(*int32)) != 1 {
		t.Errorf("3C.json requests: %v", c)
	}
	st := l.Stats()
	if st.Total != 3 || st.Unknown != 1 || !st.OK {
		t.Errorf("%+v", st)
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, FileName)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file: %v %v", fi, err)
	}
	// restart: the cache comes from the file, no network needed
	srv.Close()
	l2 := newLookup(t, "http://127.0.0.1:1/db/", dir)
	defer l2.Close(time.Now())
	if err := l2.Load(); err != nil {
		t.Fatal(err)
	}
	if in := l2.Get("3c01c3"); in.Status != "ok" || in.TypeCode != "E190" {
		t.Errorf("after restart: %+v", in)
	}
}

func TestNetworkErrorRetries(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "http://127.0.0.1:1/db/", dir)
	defer l.Close(time.Now())
	l.Get("3c01c3")
	for i := 0; i < 200 && l.Stats().OK; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	st := l.Stats()
	if st.OK || st.Error == "" || st.ErrorSinceMs == 0 {
		t.Fatalf("%+v", st)
	}
	if in := l.Get("3c01c3"); in.Status != "" {
		t.Errorf("must stay unresolved: %+v", in)
	}
	l.mu.Lock()
	retry := l.cache["3c01c3"].retryAt
	l.mu.Unlock()
	if d := time.Until(retry); d < 9*time.Minute || d > 11*time.Minute {
		t.Errorf("retry in %v", d)
	}
}

func TestUnknownNeverErases(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "", dir)
	defer l.Close(time.Now())
	l.Get("3c01c3")
	now := time.Now()
	l.mu.Lock()
	r := l.cache["3c01c3"]
	l.apply(r, Info{TypeCode: "E190", Registration: "D-AAAA"}, true, now)
	l.apply(r, Info{TypeCode: "E195", Registration: "D-AAAA"}, true, now.Add(time.Hour))
	l.apply(r, Info{}, false, now.Add(2*time.Hour)) // vanished from the source
	got := r.Info
	l.mu.Unlock()
	if got.TypeCode != "E195" || got.Status != "ok" {
		t.Fatalf("known data erased: %+v", got)
	}
}

func TestPathChangeWritesToNewFile(t *testing.T) {
	d1, d2 := t.TempDir(), t.TempDir()
	cur := d1
	var mu sync.Mutex
	l := New(func() string { mu.Lock(); defer mu.Unlock(); return filepath.Join(cur, FileName) }, func() string { return "" }, time.Hour)
	defer l.Close(time.Now())
	l.Get("a00001")
	l.mu.Lock()
	l.apply(l.cache["a00001"], Info{TypeCode: "C172"}, true, time.Now())
	l.mu.Unlock()
	if err := l.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cur = d2
	mu.Unlock()
	l.Get("a00002")
	l.mu.Lock()
	l.apply(l.cache["a00002"], Info{TypeCode: "B738"}, true, time.Now())
	l.mu.Unlock()
	if err := l.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d2, FileName)); err != nil {
		t.Fatal(err)
	}
	var n2 int
	db2, err := openDB(filepath.Join(d2, FileName))
	if err != nil {
		t.Fatal(err)
	}
	db2.QueryRow(`SELECT count(*) FROM aircraft`).Scan(&n2)
	db2.Close()
	if n2 != 2 || l.Stats().Total != 2 { // the first entry was copied along (VACUUM INTO)
		t.Errorf("%+v", l.Stats())
	}
}

func TestCopyTo(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "", dir)
	defer l.Close(time.Now())
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "copy.db")
	if err := l.CopyTo(context.Background(), dst, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := l.CopyTo(context.Background(), dst, time.Now()); err == nil {
		t.Error("existing target accepted")
	}
	if l.Dir() != dir {
		t.Errorf("Dir %s", l.Dir())
	}
}

// The live page asks for aircraft while the file is copied for a backup: that must not wait for the copy.
func TestCopyToDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "", dir)
	defer l.Close(time.Now())
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 150000)
		INSERT INTO aircraft(hex, registration, type_desc, status) SELECT printf('%06x', i), 'R'||i, 'invented type '||i, 'ok' FROM n`); err != nil {
		t.Fatal(err)
	}
	dst, done := filepath.Join(dir, "copy.db"), make(chan error, 1)
	go func() { done <- l.CopyTo(context.Background(), dst, time.Now()) }()
	for during := 0; ; {
		_, err := os.Stat(dst)
		l.Get("abc123")
		select {
		case err := <-done:
			if err != nil || during == 0 {
				t.Errorf("%d answers during the copy, %v", during, err)
			}
			return
		default:
			if err == nil {
				during++
			}
		}
	}
}

// A server without data about aircraft says nothing about any of them; with another address the aircraft that
// were unknown are asked for again, also after a restart.
func TestAnotherAddressAsksAgain(t *testing.T) {
	var hits, none sync.Map
	good := piaware(t, &hits)
	defer good.Close()
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := none.LoadOrStore("all", new(int32))
		atomic.AddInt32(c.(*int32), 1)
		http.NotFound(w, r)
	}))
	defer foreign.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // knows no aircraft
		if strings.HasSuffix(r.URL.Path, "icao_aircraft_types.json") {
			w.Write([]byte("{}"))
			return
		}
		http.NotFound(w, r)
	}))
	defer other.Close()

	dir := t.TempDir()
	var base atomic.Value
	base.Store(foreign.URL + "/db/")
	l := New(func() string { return filepath.Join(dir, FileName) }, func() string { return base.Load().(string) }, time.Hour)
	l.gap = time.Millisecond
	var ahead atomic.Int64
	l.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	l.Start()
	for _, hex := range []string{"3c01c3", "4bb0e8", "3cffff"} {
		l.Get(hex)
	}
	time.Sleep(100 * time.Millisecond)
	if in := l.Get("3c01c3"); in.Status != "" || !l.Stats().OK || l.Stats().Unknown != 0 {
		t.Errorf("no data there: %+v, %+v", in, l.Stats())
	}
	if c, _ := none.Load("all"); atomic.LoadInt32(c.(*int32)) != 1 {
		t.Errorf("asked %d times", atomic.LoadInt32(c.(*int32)))
	}
	ahead.Store(int64(retryAfter + time.Minute))
	base.Store(other.URL + "/db/")
	if in := waitStatus(t, l, "3c01c3"); in.Status != "unknown" {
		t.Fatalf("other server: %+v", in)
	}
	waitStatus(t, l, "4bb0e8")
	base.Store(good.URL + "/db/")
	waitStatus(t, l, "3cffff") // any request notices the new address
	for i := 0; i < 400 && l.Get("3c01c3").TypeCode == ""; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if in := l.Get("3c01c3"); in.TypeCode != "E190" {
		t.Errorf("not asked again: %+v", in)
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
}

// The receiver gets new data now and then: its files are read again after a day.
func TestReceiverFilesAreReadAgain(t *testing.T) {
	var hits sync.Map
	srv := piaware(t, &hits)
	defer srv.Close()
	l := New(func() string { return filepath.Join(t.TempDir(), FileName) }, func() string { return srv.URL + "/db/" }, time.Hour)
	now := time.Now()
	l.now = func() time.Time { return now }
	for i, step := range []struct {
		later time.Duration
		want  int32
	}{{0, 1}, {23 * time.Hour, 1}, {2 * time.Hour, 2}, {time.Hour, 2}} {
		now = now.Add(step.later)
		l.Get(fmt.Sprintf("3c01c%d", i))
		l.process(<-l.queue)
		if c, ok := hits.Load("/db/3C.json"); !ok || atomic.LoadInt32(c.(*int32)) != step.want {
			t.Errorf("step %d: %v requests, want %d", i, c, step.want)
		}
	}
}
