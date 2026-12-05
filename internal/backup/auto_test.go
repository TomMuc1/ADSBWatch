package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

func berlin() *time.Location {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return loc
}

func TestRunAuto(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	free := uint64(10 << 30)
	builds := 0
	run := func(day string) ([]string, error) {
		t.Helper()
		now, err := time.ParseInLocation("2006-01-02 15:04", day+" 03:30", berlin())
		if err != nil {
			t.Fatal(err)
		}
		written, size, err := runAuto(dir, now, func(string) (uint64, error) { return free, nil },
			func(w io.Writer) error { builds++; _, err := io.WriteString(w, "zip "+day); return err })
		if len(written) > 0 && size != int64(len("zip "+day)) {
			t.Errorf("%s: size %d", day, size)
		}
		return written, err
	}
	expect := func(day, want string) {
		t.Helper()
		written, err := run(day)
		if err != nil {
			t.Fatalf("%s: %v", day, err)
		}
		if got := strings.Join(written, " "); got != want {
			t.Errorf("%s: wrote %q, want %q", day, got, want)
		}
	}
	files := func() string {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, e := range ents {
			n = append(n, strings.NewReplacer("adsbwatch-", "", ".zip", "").Replace(e.Name()))
		}
		sort.Strings(n)
		return strings.Join(n, " ")
	}

	// first run: both due, one ZIP built and copied
	expect("2026-10-01", "adsbwatch-weekly-2026-10-01.zip adsbwatch-monthly-2026-10.zip")
	if builds != 1 {
		t.Errorf("built %d times", builds)
	}
	for _, n := range []string{"adsbwatch-weekly-2026-10-01.zip", "adsbwatch-monthly-2026-10.zip"} {
		b, _ := os.ReadFile(filepath.Join(dir, n))
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || string(b) != "zip 2026-10-01" || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: %q %v", n, b, err)
		}
	}
	expect("2026-10-07", "") // 6 days later
	expect("2026-10-08", "adsbwatch-weekly-2026-10-08.zip")
	expect("2026-10-15", "adsbwatch-weekly-2026-10-15.zip")
	expect("2026-10-22", "adsbwatch-weekly-2026-10-22.zip")
	// a rest of an interrupted run goes, even when nothing is due
	os.WriteFile(filepath.Join(dir, "adsbwatch-weekly-2026-10-23.zip.tmp"), []byte("half"), 0o600)
	expect("2026-10-23", "")
	// the fifth week removes the oldest
	expect("2026-10-29", "adsbwatch-weekly-2026-10-29.zip")
	// a new month
	expect("2026-11-01", "adsbwatch-monthly-2026-11.zip")
	want := "monthly-2026-10 monthly-2026-11 notes.txt weekly-2026-10-08 weekly-2026-10-15 weekly-2026-10-22 weekly-2026-10-29"
	if got := files(); got != want {
		t.Errorf("files: %s", got)
	}

	free = autoMinFree - 1
	if _, err := run("2026-12-01"); err == nil || !strings.Contains(err.Error(), "free") {
		t.Errorf("no space: %v", err)
	}
	if got := files(); got != want {
		t.Errorf("no space changed: %s", got)
	}
	// little space: old monthly backups go, the newest stays
	free = autoWantFree - 1
	expect("2026-12-01", "adsbwatch-weekly-2026-12-01.zip adsbwatch-monthly-2026-12.zip")
	if got, want := files(), "monthly-2026-12 notes.txt weekly-2026-10-15 weekly-2026-10-22 weekly-2026-10-29 weekly-2026-12-01"; got != want {
		t.Errorf("little space: %s", got)
	}

	s, err := Summary(dir)
	if err != nil || s.Count != 5 || s.Bytes != 5*int64(len("zip 2026-12-01")) || s.Newest.In(berlin()).Format("01-02") != "12-01" {
		t.Errorf("summary: %+v %v", s, err)
	}

	// a failing build leaves nothing behind
	free = 10 << 30
	before := files()
	_, _, err = runAuto(dir, time.Date(2027, 1, 5, 4, 0, 0, 0, time.UTC), nil, func(w io.Writer) error {
		io.WriteString(w, "half")
		return errors.New("broken")
	})
	if err == nil || files() != before {
		t.Errorf("failing build: %v, %s", err, files())
	}
}

func TestAutoRun(t *testing.T) {
	var off *Auto
	off.Run(context.Background(), time.Now()) // without a backup folder nothing happens

	dir := t.TempDir()
	var events []string
	fail := true
	a := &Auto{
		Dir:   dir,
		State: &StateFile{Path: filepath.Join(t.TempDir(), StateName)},
		Build: func(w io.Writer, _ time.Time) error {
			if fail {
				return errors.New("broken")
			}
			_, err := io.WriteString(w, "zip")
			return err
		},
		Event: func(_ time.Time, level, msg string) {
			events = append(events, level+" "+i18n.Unpack("en", msg))
		},
	}
	now := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)
	a.Run(context.Background(), now)
	if len(events) != 1 || !strings.HasPrefix(events[0], "warn ") || !strings.Contains(events[0], "broken") {
		t.Fatalf("events: %v", events)
	}
	if got := i18n.Unpack("en", a.State.Load().AutoError); !strings.Contains(got, "broken") {
		t.Errorf("kept error: %q", got)
	}
	fail, events = false, nil
	a.Run(context.Background(), now.AddDate(0, 0, 1))
	if len(events) != 1 || !strings.HasPrefix(events[0], "info ") || !strings.Contains(events[0], "weekly-2026-10-02") || !strings.Contains(events[0], "1 MB") {
		t.Errorf("events: %v", events)
	}
	if e := a.State.Load().AutoError; e != "" {
		t.Errorf("error not cleared: %s", e)
	}
	// shutting down: no event, no rest
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	events = nil
	a.Run(ctx, now.AddDate(0, 1, 0))
	if m, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(events) != 0 || len(m) != 0 {
		t.Errorf("after cancel: %v %v", events, m)
	}
}
