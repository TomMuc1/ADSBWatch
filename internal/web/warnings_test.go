package web

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/sqlitedrv"
)

func TestWarningsSpace(t *testing.T) {
	s := cfgServer(t)
	read := func() (out struct{ Space *spaceDTO }) {
		t.Helper()
		if c := getJSON(t, s, "/api/warnings", &out); c != 200 {
			t.Fatal(c)
		}
		return out
	}
	if w := read(); w.Space != nil {
		t.Errorf("without a state: %+v", w)
	}
	s.BackupState = &backup.StateFile{Path: filepath.Join(t.TempDir(), backup.StateName)}
	if w := read(); w.Space != nil {
		t.Errorf("nothing to warn of: %+v", w)
	}
	if err := s.BackupState.Update(func(st *backup.State) { st.LowSpace = true }); err != nil {
		t.Fatal(err)
	}
	if w := read(); w.Space == nil || w.Space.FreeBytes == 0 || w.Space.NeedBytes < 5<<30 || w.Space.NeedBytes-w.Space.ReplaceBytes != 2<<30 || w.Space.Replacing {
		t.Errorf("low space: %+v", w.Space)
	}
	if err := s.BackupState.Update(func(st *backup.State) { st.KeepSize, st.DeletedBefore = 5, "2026-03-04" }); err != nil {
		t.Fatal(err)
	}
	if w := read(); w.Space == nil || !w.Space.Replacing || w.Space.DeletedBefore != "2026-03-04" {
		t.Errorf("replacing: %+v", w.Space)
	}
	if w := postBody(s, "/api/warnings", `{}`); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
}

// Damage is shown until the file is replaced; a download is no backup meanwhile.
func TestWarningsDamage(t *testing.T) {
	s, _ := dlServer(t)
	s.BackupState = &backup.StateFile{Path: filepath.Join(t.TempDir(), backup.StateName)}
	damage := func() {
		t.Helper()
		if err := s.BackupState.Update(func(st *backup.State) {
			st.Checked = 5000
			st.SetDamage(backup.KindOverflights, "page 7 is broken")
			st.SetDamage(backup.KindMetrics, "page 8 is broken")
		}); err != nil {
			t.Fatal(err)
		}
	}
	damaged := func() string {
		t.Helper()
		var out struct{ Damaged []string }
		if c := getJSON(t, s, "/api/warnings", &out); c != 200 {
			t.Fatal(c)
		}
		return strings.Join(out.Damaged, ",")
	}
	if got := damaged(); got != "" {
		t.Errorf("sound: %s", got)
	}
	damage()
	if got := damaged(); got != "adsbwatch.db,metrics.db" {
		t.Errorf("damaged: %s", got)
	}
	var sys struct{ Check checkDTO }
	if getJSON(t, s, "/api/system", &sys); sys.Check.TimeMS != 5000 || len(sys.Check.Damage) != 2 || sys.Check.Damage[0].Error != "page 7 is broken" {
		t.Errorf("status page: %+v", sys.Check)
	}
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 200 || s.BackupState.Load().LastDownload != 0 {
		t.Errorf("download: %d, counted at %d", w.Code, s.BackupState.Load().LastDownload)
	}
	for _, c := range []struct {
		kind backup.Kind
		want string
	}{{backup.KindSettings, "adsbwatch.db,metrics.db"}, {backup.KindOverflights, "metrics.db"}, {backup.KindMetrics, ""}} {
		if err := s.BackupState.Reported(c.kind); err != nil || damaged() != c.want {
			t.Errorf("%s replaced: %s, %v", c.kind, damaged(), err)
		}
	}
}

// One database that cannot be read must not keep the others from being saved.
func TestBackupWithoutUnreadable(t *testing.T) {
	s, dir := dlServer(t)
	s.BackupState = &backup.StateFile{Path: filepath.Join(t.TempDir(), backup.StateName)}
	good := s.ACCopy
	s.ACCopy = func(context.Context, string) error { return errors.New("file is not a database") }
	s.Unusable = func() []string { return []string{"aircraft.db"} }
	if err := s.BackupState.Update(func(st *backup.State) { st.Missing.Metrics = 77 }); err != nil {
		t.Fatal(err)
	}
	type warned struct {
		Unusable []string
		Missing  backup.PerFile
	}
	var out warned
	if getJSON(t, s, "/api/warnings", &out); strings.Join(out.Unusable, ",") != "aircraft.db" || out.Missing.Metrics != 77 {
		t.Errorf("%+v", out)
	}
	load := func(token string) (names []string, job backupJobDTO) {
		t.Helper()
		w := get(s.Handler(), "/api/backup?token="+token, "127.0.0.1:1")
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		_, names = unzip(t, w.Body.Bytes())
		getJSON(t, s, "/api/backup/job?token="+token, &job)
		noTemp(t, dir)
		return names, job
	}
	names, job := load("A1")
	if got := strings.Join(names, " "); strings.Contains(got, "aircraft.db") || !strings.Contains(got, "adsbwatch.db") || !strings.Contains(got, "metrics.db") {
		t.Errorf("content: %s", got)
	}
	if job.Token != "done" || !strings.Contains(job.Note, "without aircraft.db") || s.BackupState.Load().LastDownload != 0 {
		t.Errorf("%+v, counted at %d", job, s.BackupState.Load().LastDownload)
	}
	s.ACCopy = good
	if _, job = load("A2"); job.Token != "done" || job.Note != "" {
		t.Errorf("%+v", job)
	}
	if st := s.BackupState.Load(); st.LastDownload == 0 || st.Missing != (backup.PerFile{}) {
		t.Errorf("%+v", st)
	}
	// None is left: a failure, which names the file. No room on the card is one, too, whatever file it hits.
	broken := func(context.Context, string) error { return errors.New("broken") }
	s.DBCopy, s.MetricsCopy, s.ACCopy = broken, broken, broken
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 409 || !strings.Contains(w.Body.String(), "aircraft.db") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	s.DBCopy, s.MetricsCopy, s.ACCopy = good, good, func(context.Context, string) error { return i18n.E("err.db.copy", "error", sqlitedrv.ErrFull) }
	if w := get(s.Handler(), "/api/backup", "127.0.0.1:1"); w.Code != 409 {
		t.Errorf("full card: %d", w.Code)
	}
	noTemp(t, dir)
}
