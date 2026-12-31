package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/store"
)

func TestSchema(t *testing.T) {
	show := func(args ...string) string {
		t.Helper()
		var b bytes.Buffer
		if err := cmdSchema(args, &b); err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(strings.TrimSpace(b.String()), "\n", ", ")
	}
	names := func(dir string) (out []string) {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	want := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	own := show()
	if strings.Contains(own, "-") || strings.Count(own, ", ") != 3 {
		t.Errorf("own versions: %q", own)
	}

	dir := t.TempDir()
	want("nothing there", show("--config_dir", dir), "adsbwatch.db -, metrics.db -, aircraft.db -, reference.db -")
	if n := names(dir); len(n) != 0 {
		t.Errorf("created: %v", n)
	}

	// The databases somewhere else, under another name; the last change is only in the log, as after a crash.
	other := t.TempDir()
	path := filepath.Join(other, "flights.db")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"database":{"path":"`+path+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := store.OpenMetrics(store.MetricsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	if _, err := d.SQL.Exec(`PRAGMA user_version = 77`); err != nil {
		t.Fatal(err)
	}
	crashed := t.TempDir()
	for _, f := range []string{"flights.db", "flights.db-wal", "metrics.db"} {
		b, err := os.ReadFile(filepath.Join(other, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(crashed, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(crashed, "config.json"), []byte(`{"database":{"path":"`+filepath.Join(crashed, "flights.db")+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(own, ", ")
	for _, dir := range []string{dir, crashed} {
		want("files", show("--config_dir", dir), "adsbwatch.db 77, "+lines[1]+", aircraft.db -, reference.db -")
	}

	// Not a database, and settings that cannot be read: no answer instead of a wrong one.
	os.WriteFile(filepath.Join(crashed, acdb.FileName), []byte(strings.Repeat("no database ", 100)), 0o600)
	if err := cmdSchema([]string{"--config_dir", crashed}, &bytes.Buffer{}); err == nil {
		t.Error("damaged file: no error")
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{`), 0o600)
	if err := cmdSchema([]string{"--config_dir", dir}, &bytes.Buffer{}); err == nil {
		t.Error("damaged settings: no error")
	}
}
