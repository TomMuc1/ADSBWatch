package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Data about the aircraft is asked for where aircraft.json comes from, not at an address of the settings that
// does not deliver. Our receiver is read from its file, which has none: then the address of the settings has it.
func TestAircraftDataFromTheAddressInUse(t *testing.T) {
	doc := func() string {
		return fmt.Sprintf(`{"now":%.1f,"messages":1,"aircraft":[{"hex":"3c6444","seen":0,"messages":1}]}`, float64(time.Now().UnixMilli())/1000)
	}
	for _, c := range []struct {
		name, data, want string
		file             bool
	}{
		{"another address", "/skyaware/data/", "/skyaware/db/", false},
		{"our file", "/data/", "/db/", true},
	} {
		asked := make(chan string, 1000)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/db/"):
				select {
				case asked <- r.URL.Path:
				default:
				}
				http.NotFound(w, r)
			case r.URL.Path == c.data+"aircraft.json":
				fmt.Fprint(w, doc())
			case r.URL.Path == c.data+"receiver.json":
				fmt.Fprint(w, `{"version":"9.0"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		dir, run := t.TempDir(), t.TempDir()
		if c.file {
			for name, body := range map[string]string{"receiver.json": `{"version":"dump1090-aw 1.0"}`, "aircraft.json": doc()} {
				f := filepath.Join(run, "dump1090-fa", name)
				os.MkdirAll(filepath.Dir(f), 0o700)
				if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		cfg := fmt.Sprintf(`{"links_version":2,"language":"en","timezone":"","receiver":{"url":%q,"interval_sec":0.2}}`, srv.URL+"/data/aircraft.json")
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		s := startDaemon(t, dir, "--run_dir", run)
		select {
		case got := <-asked:
			if !strings.HasPrefix(got, c.want) {
				t.Errorf("%s: asked for %s, want %s", c.name, got, c.want)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: nobody asked for data about the aircraft\n%s", c.name, s.out)
		}
		srv.Close()
	}
}
