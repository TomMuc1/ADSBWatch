package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/store"
)

// TestFiguresDB replays the sample with --db: the hours in metrics.db are the hours printed.
func TestFiguresDB(t *testing.T) {
	db := filepath.Join(t.TempDir(), "metrics.db")
	var out bytes.Buffer
	if err := runFigures(&out, []string{"../../testdata/sample.ndjson"}, "50.0,8.0", false, db, false); err != nil {
		t.Fatal(err)
	}
	var printed []string
	for _, l := range strings.Split(out.String(), "\n") {
		if len(l) > 16 && l[4] == '-' && l[7] == '-' {
			printed = append(printed, l[:16])
		}
	}
	if len(printed) == 0 {
		t.Fatalf("no hours printed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "metrics.db: ") || !strings.Contains(out.String(), "heap peak") {
		t.Errorf("no size or heap line:\n%s", out.String())
	}
	if m, _ := filepath.Glob(db + "-passes.db*"); len(m) > 0 {
		t.Errorf("scratch overflight database left: %v", m)
	}
	d, err := store.OpenMetrics(db)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	bs, err := d.ReadNeeded(0, 1<<40, figures.Hour, store.NeedAll&^store.NeedAc)
	if err != nil {
		t.Fatal(err)
	}
	var stored []string
	for _, b := range bs {
		stored = append(stored, time.Unix(b.TS, 0).UTC().Format("2006-01-02 15:04"))
	}
	if strings.Join(stored, ",") != strings.Join(printed, ",") {
		t.Errorf("hours in file %v, printed %v", stored, printed)
	}
}

// Two runs on one file, the second starting within the open hour: the hour holds both runs (only
// the step to the first poll after the restart is missing, it is the new starting value), not
// only the second.
func TestFiguresDBRestart(t *testing.T) {
	lines, err := os.ReadFile("../../testdata/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	all := strings.SplitAfter(strings.TrimSpace(string(lines)), "\n")
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.ndjson"), filepath.Join(dir, "b.ndjson")
	cut := len(all) * 3 / 4 // after 12:00, within the open hour
	if err := os.WriteFile(a, []byte(strings.Join(all[:cut], "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte(strings.Join(all[cut:], "")), 0o644); err != nil {
		t.Fatal(err)
	}
	hours := func(db string, runs ...[]string) map[int64]int64 {
		for _, files := range runs {
			if err := runFigures(io.Discard, files, "50.0,8.0", false, db, false); err != nil {
				t.Fatal(err)
			}
		}
		d, err := store.OpenMetrics(db)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		bs, err := d.ReadNeeded(0, 1<<40, figures.Hour, store.NeedAll&^store.NeedAc)
		if err != nil {
			t.Fatal(err)
		}
		m := map[int64]int64{}
		for _, b := range bs {
			m[b.TS] = b.Messages
		}
		return m
	}
	one := hours(filepath.Join(dir, "one.db"), []string{"../../testdata/sample.ndjson"})
	first := hours(filepath.Join(dir, "first.db"), []string{a})
	second := hours(filepath.Join(dir, "second.db"), []string{b})
	two := hours(filepath.Join(dir, "two.db"), []string{a}, []string{b})
	if len(one) != 1 || len(two) != 1 {
		t.Fatalf("hours: one run %v, two runs %v", one, two)
	}
	for ts, n := range one {
		if lost := n - two[ts]; lost < 0 || lost > n-first[ts]-second[ts] {
			t.Errorf("hour %d: one run %d, two runs %d, the parts %d + %d", ts, n, two[ts], first[ts], second[ts])
		}
		if two[ts] <= second[ts] {
			t.Errorf("hour %d: two runs %d, only the second run's %d", ts, two[ts], second[ts])
		}
	}
}
