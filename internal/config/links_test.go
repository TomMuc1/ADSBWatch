package config

// The one-time replacement of the external links (SPEC 4).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// config112 is a config.json as version 1.12.0 wrote it: no links_version. The callsign
// link is the own one of the user, the registration link was emptied on purpose.
const config112 = `{
  "language": "de",
  "units": "aviation",
  "timezone": "Europe/Berlin",
  "zone": {"radius_km": 12, "height_from_m": 0, "height_to_m": 3000},
  "display": {
    "labels": {"name": "reg", "extra": "type"},
    "links": {"call": "https://example.com/{call}", "reg": "", "hex": "https://globe.adsbexchange.com/?icao={hex}"}
  },
  "mail_password": "test-secret"
}
`

func readConfig(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLinksReplacedOnce(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), config112)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	if c.Display.Links != DefaultDisplay().Links {
		t.Errorf("links not replaced: %+v", c.Display.Links)
	}
	if c.Language != "de" || c.Units != "aviation" || c.Zone.RadiusKm != 12 ||
		c.Display.Labels != (Labels{Name: LabelReg, Extra: ExtraType}) || s.MailPassword() != "test-secret" {
		t.Errorf("other settings changed: %+v", c)
	}
	if f := readConfig(t, dir); !strings.Contains(f, `"links_version": 2`) || strings.Contains(f, "example.com") ||
		!strings.Contains(f, "test-secret") {
		t.Errorf("file not rewritten:\n%s", f)
	}

	// Links changed afterwards survive saving and restarting.
	c.Display.Links = Links{Call: "https://example.org/{call}", Reg: "", Hex: ""}
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Get().Display.Links; got != c.Display.Links {
		t.Errorf("replaced again: %+v", got)
	}
}

func TestNewInstallationHasLinksVersion(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if f := readConfig(t, dir); !strings.Contains(f, `"links_version": 2`) {
		t.Errorf("no links_version:\n%s", f)
	}
}

func TestImportReplacesOldLinks(t *testing.T) {
	const own = `"display": {"links": {"call": "https://example.com/{call}", "reg": "", "hex": ""}}`
	for name, tc := range map[string]struct {
		backup string
		want   Links
	}{
		"without version": {`{` + own + `}`, DefaultDisplay().Links},
		"older version":   {`{"links_version": 1, ` + own + `}`, DefaultDisplay().Links},
		"current version": {`{"links_version": 2, ` + own + `}`, Links{Call: "https://example.com/{call}"}},
	} {
		s, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		apply, err := s.PrepareImport([]byte(tc.backup))
		if err != nil {
			t.Fatal(name, err)
		}
		if _, err := apply(); err != nil {
			t.Fatal(name, err)
		}
		if got := s.Get().Display.Links; got != tc.want {
			t.Errorf("%s: %+v", name, got)
		}
		b, err := s.Export()
		if err != nil || !strings.Contains(string(b), `"links_version": 2`) {
			t.Errorf("%s: export without links_version: %v", name, err)
		}
	}
}
