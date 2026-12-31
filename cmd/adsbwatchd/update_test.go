package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/update"
)

func TestReportUpdate(t *testing.T) {
	dir := t.TempDir()
	st := &backup.StateFile{Path: filepath.Join(dir, backup.StateName)}
	var events []string
	event := func(_ time.Time, level, text string) { events = append(events, level+" "+i18n.Unpack("en", text)) }
	start := int64(0)
	for _, c := range []struct {
		what, version, result, want string
		running                     bool
	}{
		{"running", "9.9.9", "", "", true},
		{"done", version, update.ResultDone, "info ADSBWatch updated to version " + version, false},
		{"late answer", version, update.ResultSilent, "info ADSBWatch updated", false},
		{"cancelled", "9.9.9", update.ResultCancelled, "", false},
		{"back", "9.9.9", update.ResultBack, "warn Update to version 9.9.9 failed: The new version did not start.", false},
		{"version not known", "", update.ResultFailed, "warn Update failed: The new version did not start.", false},
	} {
		start++
		p := update.Progress{Version: c.version, From: "2.0.0", StartedMS: start, EndedMS: 5, Result: c.result, Error: i18n.PackKey("err.update.back")}
		if c.running {
			p.EndedMS = 0
		}
		b, _ := json.Marshal(p)
		os.WriteFile(filepath.Join(dir, "progress.json"), b, 0o644)
		events = nil
		reportUpdate(dir, st, event)
		reportUpdate(dir, st, event)
		if got := strings.Join(events, "|"); !strings.HasPrefix(got, c.want) || (c.want == "") != (got == "") || len(events) > 1 {
			t.Errorf("%s: %q", c.what, got)
		}
	}
	events = nil
	reportUpdate(dir, &backup.StateFile{Path: st.Path}, event) // after a restart
	if len(events) != 0 {
		t.Errorf("reported again: %v", events)
	}
}
