package record

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const sampleJSON = `{"now":1700000000.5,"messages":10,"aircraft":[
 {"hex":"3c6444","flight":"DLH123  ","alt_baro":35000,"lat":50.1,"lon":8.6,"gs":450},
 {"hex":"3c6445","alt_baro":"ground","lat":50.0,"lon":8.5},
 {"hex":"abcdef"}]}`

func TestCandidates(t *testing.T) {
	for in, want := range map[string][]string{
		"http://192.168.1.10:8080/data/aircraft.json": {
			"http://192.168.1.10:8080/data/aircraft.json",
			"http://192.168.1.10:8080/skyaware/data/aircraft.json",
			"http://192.168.1.10/skyaware/data/aircraft.json",
			"http://192.168.1.10:8080/tar1090/data/aircraft.json",
			"http://192.168.1.10/tar1090/data/aircraft.json",
		},
		"http://192.168.1.10/tar1090/data/aircraft.json": { // no port: no duplicates
			"http://192.168.1.10/tar1090/data/aircraft.json",
			"http://192.168.1.10/skyaware/data/aircraft.json",
		},
		"nonsense": {"nonsense"},
	} {
		if got := Candidates(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got  %q\n want %q", in, got, want)
		}
	}
}

func TestRunAndRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(sampleJSON))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	n, err := Run(context.Background(), &buf, Options{URL: srv.URL, Interval: 20 * time.Millisecond, Duration: 150 * time.Millisecond})
	if err != nil || n < 3 {
		t.Fatalf("Run: n=%d err=%v", n, err)
	}
	es, err := Read(&buf)
	if err != nil || len(es) != n {
		t.Fatalf("Read: %d entries (want %d), err=%v", len(es), n, err)
	}
	s, err := Summarize(es)
	if err != nil {
		t.Fatal(err)
	}
	if s.MaxAircraft != 3 || s.MaxWithPos != 2 || s.Distinct != 3 || !s.SawGround {
		t.Errorf("unexpected summary: %+v", s)
	}
}

func TestRunFallbackOn404(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/skyaware/data/aircraft.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(sampleJSON))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var buf bytes.Buffer
	n, _ := Run(context.Background(), &buf, Options{URL: srv.URL + "/data/aircraft.json", Interval: 20 * time.Millisecond, Duration: 100 * time.Millisecond})
	if n == 0 {
		t.Fatal("expected fallback URL to be used")
	}
}

func TestRunSkipsBadResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json"))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	n, _ := Run(context.Background(), &buf, Options{URL: srv.URL, Interval: 20 * time.Millisecond, Duration: 100 * time.Millisecond})
	if n != 0 || buf.Len() != 0 {
		t.Fatalf("bad JSON must not be recorded, n=%d", n)
	}
}

func TestReadErrors(t *testing.T) {
	if _, err := Read(strings.NewReader("{broken\n")); err == nil {
		t.Error("expected error for malformed line")
	}
	if _, err := Read(strings.NewReader(`{"t":0}` + "\n")); err == nil {
		t.Error("expected error for missing fields")
	}
	if es, err := Read(strings.NewReader("\n\n")); err != nil || len(es) != 0 {
		t.Error("blank lines should be ignored")
	}
}
