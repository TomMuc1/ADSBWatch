package record

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// readCapture reads all lines of a capture file; a cut-off last gzip member
// (power failure) ends the reading without an error.
func readCapture(t *testing.T, name string) []CaptureLine {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var out []CaptureLine
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1<<20), 32<<20)
	for sc.Scan() {
		var l CaptureLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	return out
}

func TestCapture(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/data/aircraft.json", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sampleJSON)) })
	mux.HandleFunc("/data/stats.json", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"total":{"messages":5}}`)) })
	mux.HandleFunc("/data/receiver.json", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"version":"x"}`)) })
	mux.HandleFunc("/status.json", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 503) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err := Capture(ctx, CaptureOptions{
		Base: srv.URL + "/",
		Dir:  dir,
		Sources: []Source{
			{Name: "aircraft", Path: "/data/aircraft.json", Every: 10 * time.Millisecond, AtSecond: -1, Timeout: time.Second},
			{Name: "stats", Path: "/data/stats.json", Every: 50 * time.Millisecond, AtSecond: -1, Timeout: time.Second},
			{Name: "receiver", Path: "/data/receiver.json", Every: time.Hour, AtSecond: -1, Timeout: time.Second},
			{Name: "status", Path: "/status.json", Every: 20 * time.Millisecond, AtSecond: -1, Timeout: time.Second},
		},
		FlushEvery: 30 * time.Millisecond, // several gzip members
		MinFree:    1,
		FreeFunc:   func(string) (uint64, error) { return 1 << 40, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.ndjson.gz"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	count, errs := map[string]int{}, map[string]int{}
	for _, l := range readCapture(t, files[0]) {
		if l.T == 0 {
			t.Fatalf("line without time: %+v", l)
		}
		if l.Err != "" {
			errs[l.Src]++
			if len(l.Body) != 0 {
				t.Errorf("failed line with body: %+v", l)
			}
		} else {
			count[l.Src]++
			if !json.Valid(l.Body) {
				t.Errorf("invalid body: %s", l.Body)
			}
		}
	}
	if count["aircraft"] < 10 || count["stats"] < 2 || count["receiver"] != 1 || count["status"] != 0 || errs["status"] < 5 {
		t.Errorf("ok %v, failed %v", count, errs)
	}
}

func TestCaptureLowDisk(t *testing.T) {
	err := Capture(context.Background(), CaptureOptions{
		Base: "http://127.0.0.1:1", Dir: t.TempDir(), MinFree: 10 << 30,
		FreeFunc: func(string) (uint64, error) { return 5 << 30, nil },
	})
	if !errors.Is(err, ErrLowDisk) {
		t.Fatalf("got %v", err)
	}
}

func TestDayWriterNewFilePerDay(t *testing.T) {
	dir := t.TempDir()
	w := &dayWriter{dir: dir, logf: func(string, ...interface{}) {}}
	loc := time.Local
	for _, ts := range []time.Time{
		time.Date(2026, 12, 15, 23, 59, 58, 0, loc),
		time.Date(2026, 12, 15, 23, 59, 59, 0, loc),
		time.Date(2026, 12, 16, 0, 0, 0, 0, loc),
	} {
		if err := w.write(CaptureLine{T: ts.UnixMilli(), Src: "aircraft", Body: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	// after a flush the file is readable even if the process dies before closing
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	w.write(CaptureLine{T: time.Date(2026, 12, 16, 0, 0, 1, 0, loc).UnixMilli(), Src: "aircraft", Body: json.RawMessage(`{}`)})
	w.gz.Flush() // partly written member, never closed
	if got := readCapture(t, filepath.Join(dir, "2026-12-16_000000.ndjson.gz")); len(got) < 1 {
		t.Errorf("new day: %d lines", len(got))
	}
	w.close()
	if got := readCapture(t, filepath.Join(dir, "2026-12-15_235958.ndjson.gz")); len(got) != 2 {
		t.Errorf("old day: %d lines", len(got))
	}
	if got := readCapture(t, filepath.Join(dir, "2026-12-16_000000.ndjson.gz")); len(got) != 2 {
		t.Errorf("new day after close: %d lines", len(got))
	}
}

// A fixed grid keeps the number of polls even when each poll takes time.
func TestCaptureKeepsRate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(4 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	Capture(ctx, CaptureOptions{Base: srv.URL, Dir: dir,
		Sources: []Source{{Name: "aircraft", Path: "/a", Every: 10 * time.Millisecond, AtSecond: -1, Timeout: time.Second}}})
	files, _ := filepath.Glob(filepath.Join(dir, "*.ndjson.gz"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	if n := len(readCapture(t, files[0])); n < 90 || n > 101 {
		t.Errorf("%d polls in 1 s at 10 ms, want about 100", n)
	}
}
