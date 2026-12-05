package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemZone(t *testing.T) {
	dir := t.TempDir()
	zoneFile, link := filepath.Join(dir, "timezone"), filepath.Join(dir, "localtime")
	oldZone, oldLink := etcTimezone, etcLocaltime
	etcTimezone, etcLocaltime = zoneFile, link
	defer func() { etcTimezone, etcLocaltime = oldZone, oldLink }()
	check := func(tz, want string) {
		t.Helper()
		t.Setenv("TZ", tz)
		if got := SystemZone(); got != want {
			t.Errorf("TZ=%q: %q, want %q", tz, got, want)
		}
	}
	check("", "UTC") // nothing there
	if err := os.Symlink("/usr/share/zoneinfo/Asia/Kolkata", link); err != nil {
		t.Fatal(err)
	}
	check("", "Asia/Kolkata")
	writeFile(t, zoneFile, "America/New_York\n")
	check("", "America/New_York")
	check(":Europe/Paris", "Europe/Paris")
	check("Nowhere/Nothing", "UTC")
}

func TestTimezoneSetting(t *testing.T) {
	t.Setenv("TZ", "Asia/Tokyo")
	c := Default()
	if c.Timezone != "" || c.ZoneName() != "Asia/Tokyo" || c.Location().String() != "Asia/Tokyo" {
		t.Errorf("default: %q %q", c.Timezone, c.ZoneName())
	}
	c.Timezone = "Asia/Kolkata"
	if c.ZoneName() != "Asia/Kolkata" || len(c.Validate()) != 0 {
		t.Errorf("Kolkata: %q %v", c.ZoneName(), c.Validate())
	}
	for _, bad := range []string{"Nowhere/Nothing", "Local", "../etc/passwd"} {
		c.Timezone = bad
		if len(c.Validate()) != 1 {
			t.Errorf("%q: %v", bad, c.Validate())
		}
	}
}

// Existing files and backups without the field keep Europe/Berlin; an explicit "" stays.
func TestTimezoneOfOldFiles(t *testing.T) {
	for file, want := range map[string]string{
		`{"language":"en"}`:                               "Europe/Berlin",
		`{"language":"en","timezone":""}`:                 "",
		`{"language":"en","timezone":"America/New_York"}`: "America/New_York",
	} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, FileName), file)
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Get().Timezone; got != want {
			t.Errorf("open %s: %q, want %q", file, got, want)
		}
		apply, err := s.PrepareImport([]byte(file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := apply(); err != nil {
			t.Fatal(err)
		}
		if got := s.Get().Timezone; got != want {
			t.Errorf("import %s: %q, want %q", file, got, want)
		}
	}
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil || s.Get().Timezone != "" {
		t.Fatalf("new installation: %v %q", err, s.Get().Timezone)
	}
	if s, err = Open(dir); err != nil || s.Get().Timezone != "" {
		t.Fatalf("new installation, second start: %v %q", err, s.Get().Timezone)
	}
}
