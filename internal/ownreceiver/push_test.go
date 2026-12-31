package ownreceiver

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCanPush(t *testing.T) {
	for v, want := range map[string]bool{"": false, "1.1.7": false, "1.2": false, "1.2.0": true, "1.2.1": true, "1.10.0": true, "2.0.0": true, "0.9.0": false, "x": false, "1.1.99": false} {
		if CanPush(v) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
}

func TestTargetStates(t *testing.T) {
	h, c := newHelper(t)
	dir := filepath.Join(h.dir, "dump1090-aw")
	os.Mkdir(dir, 0o755)
	now := time.Now()
	file := func(second string, since int64) {
		body := fmt.Sprintf(`{ "now" : 1, "connectors" : [
  { "number" : 1, "connected" : true, "since" : 1700000000, "bytes_per_second" : 44000 },
  { "number" : 2, "connected" : %s, "since" : %d, "bytes_per_second" : 0 }
] }`, second, since)
		if err := os.WriteFile(filepath.Join(dir, "connectors.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const line = "a,1,beast_out b,1,beast_out"
	states := func(st State, enabled ...bool) string {
		s := ""
		for _, x := range c.TargetStates(enabled, line, st, now) {
			s += x.State + " "
		}
		return s
	}
	ours := State{Connectors: line}
	if got := states(ours, true, false, true); got != "applying off applying " {
		t.Errorf("no file: %s", got)
	}
	file("false", now.Unix()-60)
	if got := states(ours, true, false, true); got != "connected off unreachable " {
		t.Errorf("both known: %s", got)
	}
	if x := c.TargetStates([]bool{true, true}, line, ours, now)[0]; x.Rate != 44000 || x.SinceMS != 1700000000000 {
		t.Errorf("%+v", x)
	}
	if got := states(State{Connectors: "a,1,beast_out"}, true, false, true); got != "applying off applying " {
		t.Errorf("other targets in the settings of the receiver: %s", got)
	}
	if got := states(ours, true); got != "applying " {
		t.Errorf("another number of targets: %s", got)
	}
	file("false", now.Unix()-2)
	if got := states(ours, true, true); got != "connected applying " {
		t.Errorf("only just started: %s", got)
	}
	os.Chtimes(filepath.Join(dir, "connectors.json"), now, now.Add(-time.Minute))
	if got := states(ours, true, true); got != "applying applying " {
		t.Errorf("an old file: %s", got)
	}
}
