package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"adsbwatch/internal/i18n"
)

func fp(v float64) *float64 { return &v }

func TestOpenCreatesDefaultsWithFileMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || st.Mode().Perm() != FileMode {
		t.Fatalf("stat %v %v", st, err)
	}
	c := s.Get()
	if c.Zone.HeightToM != 2000 || c.Web.Port != 8090 || c.Receiver.IntervalSec != 1 || c.HouseSet() {
		t.Errorf("defaults wrong: %+v", c)
	}
}

func TestUpdatePersistsAndNotifies(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	var gotOld, gotNew Config
	s.Subscribe(func(o, n Config) { gotOld, gotNew = o, n })
	c := s.Get()
	c.House = House{Lat: fp(50.1), Lon: fp(8.6)}
	c.Zone.HeightToM = 1200
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	if gotOld.Zone.HeightToM != 2000 || gotNew.Zone.HeightToM != 1200 {
		t.Errorf("notify: %v %v", gotOld.Zone.HeightToM, gotNew.Zone.HeightToM)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	g := s2.Get()
	if !g.HouseSet() || g.Zone.HeightToM != 1200 {
		t.Errorf("not persisted: %+v", g)
	}
	if st, _ := os.Stat(filepath.Join(dir, FileName)); st.Mode().Perm() != FileMode {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestUpdateRejectsInvalidAndKeepsOld(t *testing.T) {
	s, _ := Open(t.TempDir())
	c := s.Get()
	c.Web.Port = 80
	c.Zone.RadiusKm = 700
	c.Receiver.URL = "ftp://x"
	c.House.Lat = fp(50) // lon missing
	c.Zone.HeightFromM, c.Zone.HeightToM = 500, 100
	err := s.Update(c)
	ve, ok := err.(*ValidationError)
	if !ok || len(ve.Problems) != 5 {
		t.Fatalf("err = %v", err)
	}
	if s.Get().Web.Port != 8090 {
		t.Error("config changed despite error")
	}
	if !strings.Contains(ve.Error(), "Receiver URL") || !strings.Contains(strings.Join(ve.Messages("de"), " "), "Empfänger-URL") {
		t.Errorf("msg: %v", ve)
	}
}

func TestPartialFileKeepsDefaults(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"zone": {"radius_km": 5, "height_from_m": 0, "height_to_m": 900, "pre_sec": 90, "post_sec": 90}}`), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	if c.Zone.HeightToM != 900 || c.Web.Port != 8090 || c.Zone.RadiusKm != 5 {
		t.Errorf("%+v", c)
	}
}

func TestBrokenFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{nope`), 0o600)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "JSON") {
		t.Errorf("err = %v", err)
	}
}

func TestGetReturnsCopy(t *testing.T) {
	s, _ := Open(t.TempDir())
	c := s.Get()
	c.House = House{Lat: fp(1), Lon: fp(2)}
	s.Update(c)
	g := s.Get()
	*g.House.Lat = 99
	if *s.Get().House.Lat != 1 {
		t.Error("Get leaked internal pointer")
	}
}

func TestAlarmAndMailDefaults(t *testing.T) {
	c := Default()
	if len(c.Alarm.Rules) != 0 || !c.Alarm.SystemAlarms {
		t.Errorf("alarm defaults: %+v", c.Alarm)
	}
	if c.Mail.Preset != "web.de" || c.Mail.Server != "smtp.web.de" || c.Mail.Port != 587 || c.Mail.Security != "starttls" || c.Mail.MaxPerHour != 20 {
		t.Errorf("mail defaults: %+v", c.Mail)
	}
	if p := c.Validate(); len(p) != 0 {
		t.Errorf("defaults invalid: %v", p)
	}
}

func validRule() AlarmRule {
	return AlarmRule{Name: "Nah", Enabled: true, Store: true, RadiusKm: 2, HeightFromM: 0, HeightToM: 1000, LockoutMin: 30}
}

func TestAlarmRuleValidation(t *testing.T) {
	c := Default()
	c.Alarm.Rules = []AlarmRule{validRule()}
	if p := c.Validate(); len(p) != 0 {
		t.Fatalf("valid rule rejected: %v", p)
	}
	bad := AlarmRule{Name: " ", Enabled: true, RadiusKm: -1, HeightFromM: 500, HeightToM: 100,
		Category: "Z9", Match: []string{"3C6444", "x_z", "TOOLONGPATTERN123*"}, LockoutMin: -1}
	dup := validRule()
	c.Alarm.Rules = []AlarmRule{bad, validRule(), dup}
	p := c.Validate()
	// name, radius, height, category, 2 entries, lockout, duplicate name
	if len(p) != 8 {
		t.Fatalf("got %d problems: %v", len(p), p)
	}
}

func TestMailValidation(t *testing.T) {
	c := Default()
	c.Mail = Mail{Preset: "x", Server: "smtp host", Port: 0, Security: "ssl",
		From: "nonsense", Recipients: []string{"a@b.de", "kaputt"}, MaxPerHour: 0}
	// preset, server, port, security, from, 1 recipient, max/h
	if p := c.Validate(); len(p) != 7 {
		t.Fatalf("got %d problems: %v", len(p), p)
	}
	c.Mail = Default().Mail
	c.Mail.From = "ADSB <adsb@web.de>"
	c.Mail.Recipients = []string{"user@example.com"}
	if p := c.Validate(); len(p) != 0 {
		t.Errorf("valid mail rejected: %v", p)
	}
}

func TestAlarmMailPersistAndCopy(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	c := s.Get()
	r := validRule()
	r.Match = []string{"3c6444"}
	c.Alarm.Rules = []AlarmRule{r}
	c.Mail.Recipients = []string{"a@b.de"}
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	g := s.Get()
	g.Alarm.Rules[0].Match[0] = "ffffff"
	g.Mail.Recipients[0] = "x@y.de"
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := s2.Get()
	if len(h.Alarm.Rules) != 1 || h.Alarm.Rules[0].Match[0] != "3c6444" || h.Mail.Recipients[0] != "a@b.de" {
		t.Errorf("not persisted or leaked: %+v", h)
	}
	if got := s.Get(); got.Alarm.Rules[0].Match[0] != "3c6444" || got.Mail.Recipients[0] != "a@b.de" {
		t.Error("Get leaked internal slices")
	}
}

func TestPasswordInConfigFile(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	if s.MailPasswordSet() {
		t.Fatal("password must start unset")
	}
	setPassword := func(s *Store, p string) error {
		return s.Change(func(_ *Config, pw *string) error { *pw = p; return nil })
	}
	if err := setPassword(s, "geheim-123"); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, FileName)
	st, err := os.Stat(cfgPath)
	if err != nil || st.Mode().Perm() != FileMode {
		t.Fatalf("config stat %v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); !os.IsNotExist(err) {
		t.Error("secrets.json must not be written any more")
	}
	b, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(b), `"mail_password": "geheim-123"`) {
		t.Errorf("password missing in config.json:\n%s", b)
	}
	// Get() must never carry the password (it feeds the API).
	gj, _ := json.Marshal(s.Get())
	if strings.Contains(string(gj), "geheim-123") || strings.Contains(string(gj), "mail_password") {
		t.Error("password leaked into Config")
	}
	// Update rewrites the whole file and keeps the password.
	c := s.Get()
	c.Zone.HeightToM = 1500
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(cfgPath)
	if !strings.Contains(string(b), "geheim-123") || !strings.Contains(string(b), `"height_to_m": 1500`) {
		t.Errorf("Update lost password or change:\n%s", b)
	}
	s2, err := Open(dir)
	if err != nil || s2.MailPassword() != "geheim-123" || s2.Get().Zone.HeightToM != 1500 {
		t.Fatalf("reload: %v", err)
	}
	// A new password keeps the other settings and "" removes the field.
	if err := setPassword(s2, ""); err != nil || s2.MailPasswordSet() {
		t.Fatal("clearing password failed")
	}
	b, _ = os.ReadFile(cfgPath)
	if strings.Contains(string(b), "mail_password") || !strings.Contains(string(b), `"height_to_m": 1500`) {
		t.Errorf("after clearing:\n%s", b)
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateSecretsExistingConfig(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), `{"zone":{"radius_km":7}}`)
	writeFile(t, filepath.Join(dir, SecretsFileName), `{"mail_password":"alt-pw"}`)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.MailPassword() != "alt-pw" || s.Get().Zone.RadiusKm != 7 {
		t.Fatalf("pw %q zone %+v", s.MailPassword(), s.Get().Zone)
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); !os.IsNotExist(err) {
		t.Error("secrets.json must be deleted")
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !strings.Contains(string(b), `"mail_password": "alt-pw"`) {
		t.Errorf("not merged:\n%s", b)
	}
	if st, _ := os.Stat(filepath.Join(dir, FileName)); st.Mode().Perm() != FileMode {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	s2, _ := Open(dir)
	if s2.MailPassword() != "alt-pw" {
		t.Error("reload lost password")
	}
}

func TestMigrateSecretsNoConfig(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, SecretsFileName), `{"mail_password":"nur-secrets"}`)
	s, err := Open(dir)
	if err != nil || s.MailPassword() != "nur-secrets" {
		t.Fatalf("%v %q", err, s.MailPassword())
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); !os.IsNotExist(err) {
		t.Error("secrets.json must be deleted")
	}
}

func TestMigrateSecretsConfigWins(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), `{"mail_password":"neu"}`)
	writeFile(t, filepath.Join(dir, SecretsFileName), `{"mail_password":"alt"}`)
	s, err := Open(dir)
	if err != nil || s.MailPassword() != "neu" {
		t.Fatalf("%v %q", err, s.MailPassword())
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); !os.IsNotExist(err) {
		t.Error("secrets.json must be deleted")
	}
}

func TestMigrateSecretsBrokenKeepsFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, SecretsFileName), `{kaputt`)
	if _, err := Open(dir); err == nil {
		t.Fatal("broken secrets.json must fail")
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); err != nil {
		t.Error("broken secrets.json must stay for inspection")
	}
}

func TestDatabaseGroup(t *testing.T) {
	c := Default()
	if c.Database.Path != "" {
		t.Fatalf("defaults %+v", c.Database)
	}
	if p := c.Validate(); len(p) != 0 {
		t.Fatal(p)
	}
	c.Database = Database{Path: "/Volumes/Daten/adsbwatch.db"}
	if p := c.Validate(); len(p) != 0 {
		t.Fatal(p)
	}
	for _, d := range []Database{{Path: "rel/x.db"}, {Path: "/a/b/"}, {Path: "/a\nb"}} {
		c.Database = d
		if p := c.Validate(); len(p) != 1 || !strings.Contains(p[0].Error(), "Database") {
			t.Errorf("%+v: %v", d, p)
		}
	}
}

// The size limit: 0 or 1 to 10 GB; a file from before the field has none, and a backup never sets it.
func TestDatabaseLimit(t *testing.T) {
	c := Default()
	for gb, ok := range map[int]bool{-1: false, 0: true, 1: true, MaxDBGB: true, MaxDBGB + 1: false} {
		c.Database.MaxGB = gb
		if p := c.Validate(); (len(p) == 0) != ok {
			t.Errorf("%d GB: %v", gb, p)
		}
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), `{"links_version":2,"language":"en","timezone":"","database":{"path":""}}`)
	s, err := Open(dir)
	if err != nil || len(s.Problems()) != 0 || s.Get().Database.MaxGB != 0 {
		t.Fatalf("file without the field: %v %v %+v", err, s.Problems(), s.Get().Database)
	}
	restore := func(file string) {
		t.Helper()
		s = importInto(t, s, []byte(file))
	}
	restore(`{"database":{"path":"","max_gb":1}}`)
	if got := s.Get().Database.MaxGB; got != 0 {
		t.Errorf("limit taken from a backup: %d", got)
	}
	c = s.Get()
	c.Database.MaxGB = 4
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{`{"database":{"max_gb":1}}`, `{"database":{"max_gb":0}}`, `{"language":"en"}`} {
		restore(file)
		if got := s.Get().Database.MaxGB; got != 4 {
			t.Errorf("%s: limit is %d", file, got)
		}
	}
}

func TestDBPath(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.DBPath(); got != filepath.Join(dir, "adsbwatch.db") {
		t.Fatal(got)
	}
	c := s.Get()
	c.Database.Path = "/x/y.db"
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	if s.DBPath() != "/x/y.db" {
		t.Fatal(s.DBPath())
	}
}

func TestOldConfigWithRemovedFieldsLoads(t *testing.T) {
	dir := t.TempDir()
	old := `{"house":{"lat":50.1,"lon":8.6,"elevation_m":110,"near_radius_m":500},"qnh_hpa":1020}`
	os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Get(); !c.HouseSet() || *c.House.Lat != 50.1 || c.Zone.HeightToM != 2000 || len(c.Validate()) != 0 {
		t.Errorf("%+v %v", c, c.Validate())
	}
	if c := s.Get(); c.House.ElevationM == nil || *c.House.ElevationM != 110 {
		t.Errorf("elevation not read: %+v", c.House)
	}
}

// config.json of versions with "Keep tracks (months)" still loads, without a notice.
func TestOldConfigWithRetentionLoadsSilently(t *testing.T) {
	dir := t.TempDir()
	old := `{"house":{"lat":50.1,"lon":8.6},"database":{"path":"","retention_months":6},"zone":{"radius_km":3,"height_from_m":0,"height_to_m":2000}}`
	os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Problems(); len(p) != 0 {
		t.Errorf("notice for the old field: %v", p)
	}
	if c := s.Get(); c.Zone.RadiusKm != 3 || c.Database.Path != "" || len(c.Validate()) != 0 {
		t.Errorf("%+v %v", c, c.Validate())
	}
}

func TestOldConfigWithNearFieldsLoadsSilently(t *testing.T) {
	dir := t.TempDir()
	old := `{"house":{"lat":50.1,"lon":8.6},"zone":{"radius_km":3,"height_from_m":0,"height_to_m":2000,"near_dbfs":-20},"alarm":{"rules":[],"system_alarms":true,"near_alarm":true}}`
	os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Problems(); len(p) != 0 {
		t.Errorf("notice for the old fields: %v", p)
	}
	if c := s.Get(); !c.Alarm.SystemAlarms || c.Zone.RadiusKm != 3 || len(c.Validate()) != 0 {
		t.Errorf("%+v %v", c, c.Validate())
	}
}

func TestHouseElevationValidation(t *testing.T) {
	c := Default()
	for _, v := range []float64{-501, 9001} {
		c.House.ElevationM = fp(v)
		if len(c.Validate()) == 0 {
			t.Errorf("%v should be invalid", v)
		}
	}
	c.House.ElevationM = fp(608)
	if len(c.Validate()) != 0 {
		t.Errorf("608 should be valid: %v", c.Validate())
	}
}

func TestLanguage(t *testing.T) {
	s, _ := Open(t.TempDir())
	if l := s.Get().Language; l != "en" {
		t.Errorf("new installation: %q", l)
	}
	c := s.Get()
	c.Language = "xx"
	if err := s.Update(c); err == nil {
		t.Error("invalid language accepted")
	}
	for file, want := range map[string]string{
		`{"web": {"port": 8090}}`:                                   "de", // existing file from before the setting
		`{"language": "fr", "web": {"port": 8090}}`:                 "fr",
		`{"language":"en","database":{"path":"/srv/adsbwatch.db"}}`: "en", // start file written by pi/install.sh
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, FileName), []byte(file), 0o600)
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Get().Language; got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
}

func TestUnits(t *testing.T) {
	s, _ := Open(t.TempDir())
	if u := s.Get().Units; u != "metric" {
		t.Errorf("new installation: %q", u)
	}
	c := s.Get()
	c.Units = "nautical"
	if err := s.Update(c); err == nil {
		t.Error("invalid units accepted")
	}
	for file, want := range map[string]string{
		`{"language": "de"}`:                      "metric", // existing file from before the setting
		`{"language": "de", "units": "imperial"}`: "imperial",
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, FileName), []byte(file), 0o600)
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Get().Units; got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
}

func TestDisplayDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), `{"language":"en"}`)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Display; got != DefaultDisplay() {
		t.Errorf("old file: %+v", got)
	}
	writeFile(t, filepath.Join(dir, FileName), `{"display":{"labels":{"extra":"type"}}}`)
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Display.Labels; got != (Labels{Name: LabelCall, Extra: ExtraType}) {
		t.Errorf("partial: %+v", got)
	}
	// the check boxes of an earlier test package are ignored
	writeFile(t, filepath.Join(dir, FileName), `{"display":{"labels":{"altitude":false,"type":true}}}`)
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Display.Labels; got != DefaultDisplay().Labels {
		t.Errorf("old fields: %+v", got)
	}
	c := s.Get()
	c.Display.Labels.Extra = "xyz"
	if err := s.Update(c); err == nil || !strings.Contains(err.Error(), "Map labels") {
		t.Errorf("invalid extra: %v", err)
	}
	c.Display.Labels.Extra = ExtraNone
	c.Display.Labels.Name = "xyz"
	if err := s.Update(c); err == nil || !strings.Contains(err.Error(), "Map labels") {
		t.Errorf("invalid name: %v", err)
	}
}

// A backup made before the display settings existed restores their defaults.
func TestImportWithoutDisplay(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	c.Display.Labels = Labels{Name: LabelHex, Extra: ExtraType}
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	s = importInto(t, s, []byte(`{"language":"en"}`))
	if got := s.Get().Display; got != DefaultDisplay() {
		t.Errorf("%+v", got)
	}
}

func TestLinkValidation(t *testing.T) {
	d := DefaultDisplay().Links
	for _, ok := range []string{"", d.Call, d.Reg, d.Hex, "HTTPS://example.com/{hex}",
		"http://192.168.1.10:8080/?r={reg}&c={call}&h={HEX}"} {
		if r := linkProblem(ok); r != "" {
			t.Errorf("%q rejected: %s", ok, r)
		}
	}
	for bad, want := range map[string]string{
		"javascript:alert(1)":                             "scheme",
		"data:text/html,x":                                "scheme",
		"ftp://x/{hex}":                                   "scheme",
		"//example.com/{hex}":                             "scheme",
		"https:///{hex}":                                  "host",
		"https://:80/{hex}":                               "host",
		"https://user@example.com/{hex}":                  "host",
		"https://example.com/{foo}":                       "placeholder",
		"https://example.com/{hex":                        "placeholder",
		"https://example.com/}":                           "placeholder",
		"https://example.com/" + strings.Repeat("a", 500): "long",
		"https://example.com/a b":                         "chars",
		"https://example.com/\n":                          "chars",
	} {
		if got := linkProblem(bad); got != want {
			t.Errorf("%q: %q, want %q", bad, got, want)
		}
	}
}

// The message names the field and the reason, in the user's language; the
// placeholders listed in the text stay as they are.
func TestLinkMessage(t *testing.T) {
	c := Default()
	c.Display.Links.Reg = "https://example.com/{foo}"
	p := c.Validate()
	if len(p) != 1 {
		t.Fatalf("%v", p)
	}
	if got, want := p[0].Error(), "Link for Registration: unknown placeholder, allowed are {call}, {reg}, {hex} and {HEX}."; got != want {
		t.Errorf("en: %q", got)
	}
	if got := i18n.Msg("de", p[0]); !strings.HasPrefix(got, "Link für Kennzeichen: unbekannter Platzhalter") {
		t.Errorf("de: %q", got)
	}
}

// A backup with a script link is rejected as a whole.
func TestImportRejectsScriptLink(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import([]byte(`{"links_version":2,"language":"de","display":{"links":{"call":"javascript:alert(1)"}}}`)); err == nil {
		t.Fatal("accepted")
	}
	if got := s.Get(); got.Display != DefaultDisplay() || got.Language != Default().Language {
		t.Errorf("changed: %+v", got.Display)
	}
}

// The storage zone and the alert rules reach up to 600 km.
func TestRadiusLimit(t *testing.T) {
	for km, ok := range map[float64]bool{0.1: true, 600: true, 600.1: false} {
		c := Default()
		c.Zone.RadiusKm = km
		if got := len(c.Validate()) == 0; got != ok {
			t.Errorf("zone %v km: valid %v", km, got)
		}
		c = Default()
		c.Alarm.Rules = []AlarmRule{{Name: "r", Enabled: true, RadiusKm: km, HeightToM: 1000}}
		if got := len(c.Validate()) == 0; got != ok {
			t.Errorf("rule %v km: valid %v: %v", km, got, c.Validate())
		}
	}
}

// The storage zone and the alert rules accept radius 0 (zone: store nothing; rule: never triggers).
func TestRadiusZero(t *testing.T) {
	for km, ok := range map[float64]bool{0: true, -0.1: false, 600: true, 600.1: false} {
		c := Default()
		c.Zone.RadiusKm = km
		if got := len(c.Validate()) == 0; got != ok {
			t.Errorf("zone %v km: valid %v: %v", km, got, c.Validate())
		}
		c = Default()
		c.Alarm.Rules = []AlarmRule{{Name: "r", Enabled: true, RadiusKm: km, HeightToM: 1000}}
		if got := len(c.Validate()) == 0; got != ok {
			t.Errorf("rule %v km: valid %v: %v", km, got, c.Validate())
		}
	}
}

func TestReflistURLsMigration(t *testing.T) {
	dir := t.TempDir()
	write := func(js string) *Store {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	same := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %q, want %q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
	}
	// 1.11.x: single "url"
	s := write(`{"language":"en","reflist":{"url":"http://example.com/a.csv"}}`)
	same(s.Get().Reflist.URLs, "http://example.com/a.csv")
	// an emptied address stays empty (no list suggested again)
	same(write(`{"language":"en","reflist":{"url":""}}`).Get().Reflist.URLs)
	// no reflist at all: the suggestion
	same(write(`{"language":"en"}`).Get().Reflist.URLs, DefaultReflistURL)
	// new form, blanks dropped
	same(write(`{"language":"en","reflist":{"urls":["http://example.com/a.csv","  ","http://example.com/b.csv"]}}`).Get().Reflist.URLs,
		"http://example.com/a.csv", "http://example.com/b.csv")
	// only "urls" is written
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	s = write(`{"language":"en","reflist":{"url":"http://example.com/a.csv"}}`)
	if err := s.Update(s.Get()); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, FileName))
	if strings.Contains(string(b), `"url": "http://example.com/a.csv"`) || !strings.Contains(string(b), `"urls"`) {
		t.Errorf("written: %s", b)
	}
	// backup from 1.11.x
	s = importInto(t, s, []byte(`{"language":"en","reflist":{"url":"http://example.com/old.csv"}}`))
	same(s.Get().Reflist.URLs, "http://example.com/old.csv")
}

func TestReflistURLsValidate(t *testing.T) {
	c := Default()
	c.Reflist.URLs = []string{"http://example.com/1", "http://example.com/2", "http://example.com/3"}
	if p := c.Validate(); len(p) != 0 {
		t.Errorf("three addresses: %v", p)
	}
	c.Reflist.URLs = append(c.Reflist.URLs, "http://example.com/4")
	if p := c.Validate(); len(p) != 1 || p[0].(*i18n.Error).Key != "err.cfg.reflist_urls" {
		t.Errorf("four addresses: %v", p)
	}
	c.Reflist.URLs = []string{"ftp://example.com/a"}
	if p := c.Validate(); len(p) != 1 || p[0].(*i18n.Error).Key != "err.reflist.url" {
		t.Errorf("ftp: %v", p)
	}
}

// Altitudes have no upper limit: a 1.11 config with a zone up to 20,000 m still loads.
func TestNoHeightLimit(t *testing.T) {
	c := Default()
	c.Zone.HeightFromM, c.Zone.HeightToM = -20000, 1e10
	r := validRule()
	r.HeightFromM, r.HeightToM = -20000, 1e10
	c.Alarm.Rules = []AlarmRule{r}
	if p := c.Validate(); len(p) != 0 {
		t.Fatalf("large altitudes must be valid: %v", p)
	}
	dir := t.TempDir()
	js := `{"language":"en","timezone":"UTC","zone":{"radius_km":3,"height_from_m":0,"height_to_m":20000}}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Zone.HeightToM; got != 20000 {
		t.Errorf("height_to_m %v, want 20000", got)
	}
}

// The selection of the storage zone is kept, copied and checked; files from before it select all.
func TestZoneSelection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), `{"links_version":2,"language":"en","timezone":"","zone":{"radius_km":9,"height_to_m":900}}`)
	s, err := Open(dir)
	if err != nil || len(s.Problems()) != 0 {
		t.Fatal(err, s.Problems())
	}
	c := s.Get()
	if !c.Zone.SelectsAll() || c.Zone.Only == nil || c.Zone.RadiusKm != 9 {
		t.Errorf("old file: %+v", c.Zone)
	}
	c.Zone.Only, c.Zone.Emergency = []string{"DLH*"}, true
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	c.Zone.Only[0] = "changed"
	s.Get().Zone.Only[0] = "changed"
	if s, err = Open(dir); err != nil || s.Get().Zone.Only[0] != "DLH*" || !s.Get().Zone.Emergency {
		t.Errorf("%v %+v", err, s.Get().Zone)
	}
	c.Zone.Only = []string{"DLH*", "a_b"}
	if p := c.Validate(); len(p) != 1 || !strings.Contains(p[0].Error(), "Storage zone: “a_b”") {
		t.Error(p)
	}
	// a backup from before the selection stores everything again
	s = importInto(t, s, []byte(`{"links_version":2,"language":"en","timezone":"","zone":{"radius_km":4,"height_to_m":900}}`))
	if !s.Get().Zone.SelectsAll() || s.Get().Zone.RadiusKm != 4 {
		t.Errorf("%+v", s.Get().Zone)
	}
}

// Rules of versions before 2.0 had a callsign pattern and hex codes in place of match.
func TestOldAlarmRules(t *testing.T) {
	for old, want := range map[string][]string{
		`"callsign":"DLH*",`:                       {"DLH*"},
		`"callsign":" DLH4AB ","hex":[],`:          {"DLH4AB"},
		`"hex":["3c6444","4d21a2"],"callsign":"",`: {"3c6444", "4d21a2"},
		`"hex":["3c6444"],"callsign":"DLH*",`:      {"3c6444"},
		`"callsign":"*","hex":[],`:                 {},
		`"callsign":"",`:                           {},
		``:                                         {},
		`"match":["EC35"],"hex":["3c6444"],`:       {"EC35"},
		`"match":[],"callsign":"DLH*",`:            {},
		`"match":null,"callsign":"DLH*",`:          {"DLH*"},
	} {
		s := openJSON(t, rule(old))
		r := s.Get().Alarm.Rules[0]
		if len(s.Problems()) != 0 || !r.Enabled || r.RadiusKm != 5 || r.LockoutMin != 30 || !reflect.DeepEqual(r.Match, want) {
			t.Errorf("%s: %+v (%s)", old, r, problemText(s))
		}
		// the same way back in from a backup
		s = importInto(t, s, []byte(rule(old)))
		if !reflect.DeepEqual(s.Get().Alarm.Rules[0].Match, want) {
			t.Errorf("%s: backup: %+v", old, s.Get().Alarm.Rules[0])
		}
		if f := readConfig(t, filepath.Dir(s.path)); strings.Contains(f, `"hex": [`) || strings.Contains(f, `"callsign"`) {
			t.Errorf("%s: old fields saved:\n%s", old, f)
		}
	}
	// switched off, it may hold anything
	s := openJSON(t, strings.Replace(rule(`"callsign":"a b _ much too long for an entry",`), `"enabled":true`, `"enabled":false`, 1))
	if r := s.Get().Alarm.Rules[0]; len(s.Problems()) != 0 || r.Enabled || len(r.Match) != 1 {
		t.Errorf("%+v (%s)", r, problemText(s))
	}
}

// importInto puts the settings of a backup into effect like a restore: the file is replaced while the service
// is not running.
func importInto(t *testing.T, s *Store, backup []byte) *Store {
	t.Helper()
	b, err := s.Import(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, b, FileMode); err != nil {
		t.Fatal(err)
	}
	n, err := Open(filepath.Dir(s.path))
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Problems()) != 0 {
		t.Errorf("imported settings: %v", n.Problems())
	}
	return n
}

// A backup from before a switch says nothing about it: the one of this device stays.
func TestImportKeepsNewSwitches(t *testing.T) {
	type switches struct{ daily, reception, mail bool }
	for _, x := range []struct {
		backup     string
		here, want switches
	}{
		{`{}`, switches{false, false, true}, switches{false, false, true}},
		{`{"alarm":{"rules":[],"system_alarms":true}}`, switches{false, false, true}, switches{false, false, true}},
		{`{"alarm":{"reception":false},"update":{}}`, switches{true, true, true}, switches{true, false, true}},
		{`{"alarm":{"reception":true,"reception_mail":false},"update":{"daily":true}}`, switches{false, false, true}, switches{true, true, false}},
		{`{"Alarm":{"Reception":false,"RECEPTION_MAIL":true},"Update":{"Daily":false}}`, switches{true, true, false}, switches{false, false, true}},
	} {
		s := openJSON(t, `{}`)
		c := s.Get()
		c.Update.Daily, c.Alarm.Reception, c.Alarm.ReceptionMail = x.here.daily, x.here.reception, x.here.mail
		if err := s.Update(c); err != nil {
			t.Fatal(err)
		}
		c = importInto(t, s, []byte(x.backup)).Get()
		if got := (switches{c.Update.Daily, c.Alarm.Reception, c.Alarm.ReceptionMail}); got != x.want {
			t.Errorf("%s into %v: %v, want %v", x.backup, x.here, got, x.want)
		}
	}
}

// Rules and backups from before the switch store the flight of every alert, as they did then.
func TestRuleStoreDefault(t *testing.T) {
	const rules = `{"alarm":{"rules":[{"name":"old","radius_km":1,"height_to_m":9},{"name":"off","radius_km":1,"height_to_m":9,"store":false},{"name":"on","radius_km":1,"height_to_m":9,"store":true}]}}`
	check := func(what string, s *Store) {
		t.Helper()
		r := s.Get().Alarm.Rules
		if len(r) != 3 || !r[0].Store || r[1].Store || !r[2].Store {
			t.Errorf("%s: %+v", what, r)
		}
	}
	s := openJSON(t, rules)
	check("settings", s)
	if err := s.Update(s.Get()); err != nil {
		t.Fatal(err)
	}
	again, err := Open(filepath.Dir(s.path))
	if err != nil {
		t.Fatal(err)
	}
	check("saved", again)
	check("backup", importInto(t, openJSON(t, `{}`), []byte(rules)))
}

// The page is told which field is wrong.
func TestFieldsOfProblems(t *testing.T) {
	c := Default()
	c.Zone.RadiusKm = -1
	c.Display.Links.Reg = "javascript:x"
	c.Alarm.Rules = []AlarmRule{{Name: "a", RadiusKm: 5, HeightToM: 100, LockoutMin: 30}, {Name: "b", Enabled: true, RadiusKm: 700, HeightToM: 100, LockoutMin: 30, Match: []string{"a_b"}}}
	c.Reflist.URLs = []string{"http://example.com/1", "http://example.com/2", "http://example.com/3", "http://example.com/4"}
	v := &ValidationError{c.Validate()}
	got := map[string]string{}
	for i, f := range v.Fields() {
		got[f] = v.Messages("en")[i]
	}
	for f, says := range map[string]string{"zone.radius_km": "Storage zone: radius", "display.links.reg": "Link for Registration", "rules.1.radius_km": "“b”: radius", "rules.1.match": "a_b", "": "aircraft list"} {
		if !strings.Contains(got[f], says) {
			t.Errorf("%q: %q", f, got[f])
		}
	}
	if len(got) != 5 {
		t.Errorf("%v", got)
	}
	types := &ValidationError{[]error{i18n.E("err.cfg.type", "field", "mail.port"), i18n.E("err.cfg.type", "field", "alarm.rules[2]")}}
	if got := strings.Join(types.Fields(), " "); got != "mail.port rules.1.name" {
		t.Errorf("wrong types: %s", got)
	}
	// Every problem that belongs to a field of the page is known.
	html, err := os.ReadFile("../web/static/settings.html")
	if err != nil {
		t.Fatal(err)
	}
	for key, f := range fieldOf {
		if strings.HasPrefix(key, "err.push.") && key != "err.push.max" {
			if !strings.Contains(string(html), `data-f="`+f+`"`) {
				t.Errorf("%s: no field %s in a target", key, f)
			}
		} else if strings.HasPrefix(key, "err.rule.") {
			if f != "einsatz" && !strings.Contains(string(html), `["`+f+`"`) {
				t.Errorf("%s: no field %s in a rule", key, f)
			}
		} else if !strings.Contains(string(html), `id="`+f+`"`) {
			t.Errorf("%s: no field %s", key, f)
		}
		if i18n.T("en", key) == key {
			t.Errorf("%s: no such text", key)
		}
	}
}

// Changes at the same time do not take each other back.
func TestChangesAtTheSameTime(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := s.Change(func(c *Config, _ *string) error {
				c.Zone.Only = append(c.Zone.Only, fmt.Sprintf("T%d", i))
				return nil
			}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	again, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := len(s.Get().Zone.Only), len(again.Get().Zone.Only); a != 100 || b != 100 {
		t.Errorf("%d kept, %d in the file", a, b)
	}
	stop := errors.New("stop")
	if err := s.Change(func(c *Config, pw *string) error { c.Language, *pw = "de", "x"; return stop }); err != stop || s.Get().Language != "en" || s.MailPasswordSet() {
		t.Errorf("changed in spite of an error: %v", err)
	}
}

// A long name is refused for new rules only.
func TestRuleNameLength(t *testing.T) {
	long := strings.Repeat("ä", 61)
	s := openJSON(t, `{"language":"en","timezone":"UTC","links_version":2,"alarm":{"rules":[{"name":"`+long+`","enabled":true,"height_to_m":100}]}}`)
	c := s.Get()
	if !c.Alarm.Rules[0].Enabled {
		t.Fatal("an existing rule was switched off")
	}
	c.Alarm.Rules[0].RadiusKm = 9
	if err := s.Update(c); err != nil {
		t.Errorf("existing name: %v", err)
	}
	c.Alarm.Rules[0].Name += "x"
	err := s.Update(c)
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Fields()[0] != "rules.0.name" {
		t.Errorf("new long name: %v", err)
	}
	c.Alarm.Rules[0].Name = strings.Repeat("ä", 60)
	if err := s.Update(c); err != nil {
		t.Errorf("60 characters: %v", err)
	}
}
