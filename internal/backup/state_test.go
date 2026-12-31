package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The file of versions with automatic backups and "Dismiss" is read; what is not used any more goes.
func TestStateOfOlderVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateName)
	if err := os.WriteFile(path, []byte(`{"last_download":5000,"dismissed":6000,"first_start":4000,"auto_error":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &StateFile{Path: path}
	if s := f.Load(); s.LastDownload != 5000 || s.FirstStart != 4000 || s.Damage.Any() || !s.CheckDue(time.Now()) {
		t.Errorf("%+v", s)
	}
	if err := f.Update(func(s *State) { s.LowSpace = true }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "dismissed") || strings.Contains(string(b), "auto_error") || !strings.Contains(string(b), `"last_download":5000`) {
		t.Errorf("%s", b)
	}
	if s := (&StateFile{Path: path}).Load(); !s.LowSpace || s.LastDownload != 5000 {
		t.Errorf("read again: %+v", s)
	}
}

func TestStateNotWrittenAndDamaged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "later", StateName)
	f := &StateFile{Path: path}
	if err := f.Update(func(s *State) { s.LastDownload = 7 }); err == nil {
		t.Fatal("no error without the folder")
	}
	if f.Load().LastDownload != 7 {
		t.Error("the change is lost")
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.Update(func(*State) {}); err != nil {
		t.Fatal(err)
	}
	if (&StateFile{Path: path}).Load().LastDownload != 7 {
		t.Error("not saved with the next update")
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := (&StateFile{Path: path}).Load(); s != (State{}) {
		t.Errorf("damaged file: %+v", s)
	}
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ago := func(days int) int64 { return now.AddDate(0, 0, -days).UnixMilli() }
	for _, c := range []struct {
		s   State
		due bool
	}{
		{State{}, false},
		{State{FirstStart: ago(29)}, false},
		{State{FirstStart: ago(30)}, true},
		{State{FirstStart: ago(300), LastDownload: ago(29)}, false},
		{State{FirstStart: ago(300), LastDownload: ago(30)}, true},
		{State{FirstStart: ago(3), LastDownload: ago(40)}, true},
	} {
		if got := c.s.Due(now); got != c.due {
			t.Errorf("%+v: %v", c.s, got)
		}
	}
}

// A database that was there and has gone is noticed once; a new installation, another folder, "Clear" and a drive that
// is not connected are no loss.
func TestLook(t *testing.T) {
	dir := t.TempDir()
	f := &StateFile{Path: filepath.Join(dir, StateName)}
	p := Paths{Settings: dir, DB: filepath.Join(dir, "data", DBName)}
	now := time.UnixMilli(1000)
	look := func(what, want string, r *Result) {
		t.Helper()
		now = now.Add(time.Second)
		gone, err := f.Look(p, r, now)
		if got := strings.Join(gone, " "); got != want || err != nil {
			t.Errorf("%s: %q, want %q (%v)", what, got, want, err)
		}
	}
	write := func(k Kind, content string) {
		t.Helper()
		if err := os.WriteFile(p.File(k), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	look("no folder", "", nil)
	if err := os.Mkdir(p.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	look("new installation", "", nil)
	for _, k := range dataKinds {
		write(k, "x")
	}
	look("all there", "", nil)
	write(KindOverflights, "")
	look("cleared", "", &Result{Kinds: []Kind{KindOverflights}, Cleared: true})
	write(KindOverflights, "x")
	look("again", "", nil)
	os.Remove(p.File(KindOverflights))
	write(KindMetrics, "")
	look("gone and empty", MetricsName+" "+DBName, nil)
	missing := now.UnixMilli()
	look("told once", "", nil)
	if s := f.Load(); s.Missing != (PerFile{Overflights: missing, Metrics: missing}) {
		t.Errorf("%+v", s.Missing)
	}
	if err := f.Reported(KindOverflights); err != nil {
		t.Fatal(err)
	}
	if s := f.Load(); s.Missing != (PerFile{Metrics: missing}) {
		t.Errorf("restored: %+v", s.Missing)
	}
	os.Rename(p.Dir(), p.Dir()+"2")
	look("folder away", "", nil)
	p.DB = filepath.Join(dir, "data2", DBName)
	look("another folder", "", nil)
	os.Remove(p.File(KindAircraft))
	look("aircraft", "aircraft.db", nil)
}

// Another version than the last one is a change, a new installation is none.
func TestStateRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateName)
	for i, c := range []struct {
		version         string
		before, changed bool
	}{{"2.1.0", false, false}, {"2.1.0", true, false}, {"2.2.0", true, true}, {"2.2.0", true, false}, {"2.1.0", true, true}} {
		f := &StateFile{Path: path} // as after a restart
		if changed, err := f.Runs(c.version, c.before); err != nil || changed != c.changed {
			t.Errorf("%d: %v %v", i, changed, err)
		}
	}
	old := &StateFile{Path: filepath.Join(t.TempDir(), StateName)}
	if changed, _ := old.Runs("2.1.0", true); !changed {
		t.Error("2.0 noted no version: with data of it, 2.1 is a change")
	}
}
