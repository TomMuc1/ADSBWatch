package acdb

import (
	"archive/zip"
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
	for hex, want := range map[string]string{"3c65d4": "DE", "4bb0e8": "TR", "a1b2c3": "US", "4840D6": "NL", "ffffff": "", "xyz": ""} {
		if got := CountryFromHex(hex); got != want {
			t.Errorf("%s: %q want %q", hex, got, want)
		}
	}
}

func TestBaseFromReceiverURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:8080/data/aircraft.json": "http://192.168.1.10:8080/db/",
		"http://pi/skyaware/data/aircraft.json?x=1":     "http://pi/skyaware/db/",
		"http://pi:8080/aircraft.json":                  "http://pi:8080/db/",
		"nonsense":                                      "",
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

func TestChangeGoesToHistoryAndUnknownNeverErases(t *testing.T) {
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
	hist, got := append([]histRow(nil), l.hist...), r.Info
	l.mu.Unlock()
	if len(hist) != 1 || hist[0].field != "type_code" || hist[0].oldV != "E190" || hist[0].newV != "E195" {
		t.Fatalf("history: %+v", hist)
	}
	if got.TypeCode != "E195" || got.Status != "ok" {
		t.Fatalf("known data erased: %+v", got)
	}
	if err := l.Flush(now); err != nil {
		t.Fatal(err)
	}
	var n int
	l.mu.Lock()
	l.db.QueryRow(`SELECT count(*) FROM aircraft_history`).Scan(&n)
	l.mu.Unlock()
	if n != 1 {
		t.Errorf("history rows: %d", n)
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

func TestBackupMakesZipAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "", dir)
	defer l.Close(time.Now())
	l.Get("3c01c3")
	l.mu.Lock()
	l.apply(l.cache["3c01c3"], Info{TypeCode: "E190"}, true, time.Now())
	l.mu.Unlock()
	p, size, err := l.Backup(time.Date(2026, 11, 24, 10, 15, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p) != "aircraft-20261124-1115.zip" || size <= 0 { // Berlin = UTC+1 in November
		t.Fatalf("%s %d", p, size)
	}
	zr, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != 1 || zr.File[0].Name != FileName || zr.File[0].UncompressedSize64 == 0 {
		t.Fatalf("%+v", zr.File)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Errorf("temp file left: %s", e.Name())
		}
	}
	if _, _, err := l.Backup(time.Date(2026, 11, 24, 10, 15, 30, 0, time.UTC)); err == nil {
		t.Error("same minute must not overwrite")
	}
}

func TestCopyToAndListBackups(t *testing.T) {
	dir := t.TempDir()
	l := newLookup(t, "", dir)
	defer l.Close(time.Now())
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "copy.db")
	if err := l.CopyTo(dst, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := l.CopyTo(dst, time.Now()); err == nil {
		t.Error("existing target accepted")
	}
	if l.Dir() != dir {
		t.Errorf("Dir %s", l.Dir())
	}
	for _, n := range []string{"aircraft-20261101-0800.zip", "aircraft-20261124-1115.zip", "aircraft-20261124-1115.tmp.db", "other.zip"} {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	os.Mkdir(filepath.Join(dir, "aircraft-dir.zip"), 0o700)
	b := ListBackups(dir)
	if len(b) != 2 || b[0].Name != "aircraft-20261124-1115.zip" || b[1].Name != "aircraft-20261101-0800.zip" || b[0].Size != 1 {
		t.Errorf("%+v", b)
	}
}
