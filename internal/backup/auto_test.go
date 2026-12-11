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
	total := uint64(20 << 30)
	builds := 0
	run := func(day string) ([]string, error) {
		t.Helper()
		now, err := time.ParseInLocation("2006-01-02 15:04", day+" 03:30", berlin())
		if err != nil {
			t.Fatal(err)
		}
		written, size, err := runAuto(dir, now, func(string) (uint64, error) { return free, nil },
			func(string) (uint64, error) { return total, nil },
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

	// first run: all three due, one ZIP built and copied
	expect("2026-10-01", "adsbwatch-weekly-2026-10-01.zip adsbwatch-monthly-2026-10.zip adsbwatch-yearly-2026.zip")
	if builds != 1 {
		t.Errorf("built %d times", builds)
	}
	for _, n := range []string{"adsbwatch-weekly-2026-10-01.zip", "adsbwatch-monthly-2026-10.zip", "adsbwatch-yearly-2026.zip"} {
		b, _ := os.ReadFile(filepath.Join(dir, n))
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || string(b) != "zip 2026-10-01" || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: %q %v", n, b, err)
		}
	}
	expect("2026-10-07", "") // 6 days later
	expect("2026-10-08", "adsbwatch-weekly-2026-10-08.zip")
	// a rest of an interrupted run goes, even when nothing is due
	os.WriteFile(filepath.Join(dir, "adsbwatch-weekly-2026-10-09.zip.tmp"), []byte("half"), 0o600)
	expect("2026-10-09", "")
	if got, want := files(), "monthly-2026-10 notes.txt weekly-2026-10-08 yearly-2026"; got != want {
		t.Errorf("one weekly stays: %s", got)
	}
	// a new month replaces the monthly one, the yearly one stays
	expect("2026-11-01", "adsbwatch-weekly-2026-11-01.zip adsbwatch-monthly-2026-11.zip")
	if got, want := files(), "monthly-2026-11 notes.txt weekly-2026-11-01 yearly-2026"; got != want {
		t.Errorf("new month: %s", got)
	}
	// a new year: all three
	expect("2027-01-02", "adsbwatch-weekly-2027-01-02.zip adsbwatch-monthly-2027-01.zip adsbwatch-yearly-2027.zip")
	want := "monthly-2027-01 notes.txt weekly-2027-01-02 yearly-2026 yearly-2027"
	if got := files(); got != want {
		t.Errorf("new year: %s", got)
	}

	free = autoMinFree - 1
	if _, err := run("2027-06-01"); err == nil || !strings.Contains(err.Error(), "free") {
		t.Errorf("no space: %v", err)
	}
	if got := files(); got != want {
		t.Errorf("no space changed: %s", got)
	}
	// little space afterwards (below 10 % of 20 GB): the oldest yearly one goes, the newest stays
	free = 2<<30 - 1
	expect("2027-06-01", "adsbwatch-weekly-2027-06-01.zip adsbwatch-monthly-2027-06.zip")
	if got, want := files(), "monthly-2027-06 notes.txt weekly-2027-06-01 yearly-2027"; got != want {
		t.Errorf("little space: %s", got)
	}
	// enough: nothing more goes
	free = 10 << 30
	expect("2027-07-01", "adsbwatch-weekly-2027-07-01.zip adsbwatch-monthly-2027-07.zip")

	s, err := Summary(dir)
	if err != nil || s.Count != 3 || s.Bytes != 3*int64(len("zip 2027-07-01")) || s.Newest.In(berlin()).Format("01-02") != "07-01" {
		t.Errorf("summary: %+v %v", s, err)
	}

	// a failing build leaves nothing behind
	before := files()
	_, _, err = runAuto(dir, time.Date(2028, 1, 5, 4, 0, 0, 0, time.UTC), nil, nil, func(w io.Writer) error {
		io.WriteString(w, "half")
		return errors.New("broken")
	})
	if err == nil || files() != before {
		t.Errorf("failing build: %v, %s", err, files())
	}
}

// Backups of the versions before the yearly ones: the newest monthly backup of every earlier year
// becomes that year's yearly backup, surplus weekly and monthly backups go.
func TestRunAutoConvertsOldBackups(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, mod time.Time) {
		p := filepath.Join(dir, "adsbwatch-"+name+".zip")
		if err := os.WriteFile(p, []byte(name), 0o640); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, mod, mod)
	}
	day := func(s string) time.Time { d, _ := time.Parse("2006-01-02", s); return d }
	for _, m := range []string{"2025-01", "2025-02", "2025-03", "2025-04", "2025-05", "2025-06", "2025-07", "2025-08", "2025-09", "2025-10", "2025-11", "2025-12", "2026-01", "2026-02"} {
		mk("monthly-"+m, day(m+"-01"))
	}
	for _, w := range []string{"2026-02-02", "2026-02-09", "2026-02-16", "2026-02-23"} {
		mk("weekly-"+w, day(w))
	}
	now := time.Date(2026, 2, 24, 3, 30, 0, 0, time.UTC)
	written, _, err := runAuto(dir, now, nil, nil, func(w io.Writer) error { _, err := io.WriteString(w, "new"); return err })
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(written, " "); got != "adsbwatch-yearly-2026.zip" {
		t.Errorf("wrote %q", got)
	}
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, strings.NewReplacer("adsbwatch-", "", ".zip", "").Replace(e.Name()))
	}
	if got, want := strings.Join(names, " "), "monthly-2026-02 weekly-2026-02-23 yearly-2025 yearly-2026"; got != want {
		t.Errorf("files: %s", got)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "adsbwatch-yearly-2025.zip"))
	if string(b) != "monthly-2025-12" {
		t.Errorf("yearly 2025 is %q, want the December backup", b)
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
