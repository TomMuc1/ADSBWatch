package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	if srv, port, sec, ok := MailPresets("gmx"); !ok || srv != "mail.gmx.net" || port != 587 || sec != "starttls" {
		t.Errorf("gmx preset: %v %v %v %v", srv, port, sec, ok)
	}
	if _, _, _, ok := MailPresets("custom"); ok {
		t.Error("custom must have no preset")
	}
}

func validRule() AlarmRule {
	return AlarmRule{Name: "Nah", Enabled: true, RadiusKm: 2, HeightFromM: 0, HeightToM: 1000, LockoutMin: 30}
}

func TestAlarmRuleValidation(t *testing.T) {
	c := Default()
	c.Alarm.Rules = []AlarmRule{validRule()}
	if p := c.Validate(); len(p) != 0 {
		t.Fatalf("valid rule rejected: %v", p)
	}
	bad := AlarmRule{Name: " ", Enabled: true, RadiusKm: -1, HeightFromM: 500, HeightToM: 100,
		Category: "Z9", Hex: []string{"3C6444", "xyz"}, Callsign: "TOOLONGPATTERN*", LockoutMin: -1}
	dup := validRule()
	c.Alarm.Rules = []AlarmRule{bad, validRule(), dup}
	p := c.Validate()
	// name, radius, height, category, 1 hex, callsign, lockout, duplicate name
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
	r.Hex = []string{"3c6444"}
	c.Alarm.Rules = []AlarmRule{r}
	c.Mail.Recipients = []string{"a@b.de"}
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	g := s.Get()
	g.Alarm.Rules[0].Hex[0] = "ffffff"
	g.Mail.Recipients[0] = "x@y.de"
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := s2.Get()
	if len(h.Alarm.Rules) != 1 || h.Alarm.Rules[0].Hex[0] != "3c6444" || h.Mail.Recipients[0] != "a@b.de" {
		t.Errorf("not persisted or leaked: %+v", h)
	}
	if got := s.Get(); got.Alarm.Rules[0].Hex[0] != "3c6444" || got.Mail.Recipients[0] != "a@b.de" {
		t.Error("Get leaked internal slices")
	}
}

func TestPasswordInConfigFile(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	if s.MailPasswordSet() {
		t.Fatal("password must start unset")
	}
	if err := s.SetMailPassword("geheim-123"); err != nil {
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
	// SetMailPassword keeps the other settings and "" removes the field.
	if err := s2.SetMailPassword(""); err != nil || s2.MailPasswordSet() {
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
	if c.Database.Path != "" || c.Database.RetentionMonths != 0 {
		t.Fatalf("defaults %+v", c.Database)
	}
	if p := c.Validate(); len(p) != 0 {
		t.Fatal(p)
	}
	c.Database = Database{Path: "/Volumes/Daten/adsbwatch.db", RetentionMonths: 12}
	if p := c.Validate(); len(p) != 0 {
		t.Fatal(p)
	}
	for _, d := range []Database{{Path: "rel/x.db"}, {Path: "/a/b/"}, {Path: "/a\nb"}, {RetentionMonths: -1}, {RetentionMonths: 601}} {
		c.Database = d
		if p := c.Validate(); len(p) != 1 || !strings.Contains(p[0].Error(), "Database") {
			t.Errorf("%+v: %v", d, p)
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
	apply, err := s.PrepareImport([]byte(`{"language":"en"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apply(); err != nil {
		t.Fatal(err)
	}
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
	if _, err := s.PrepareImport([]byte(`{"links_version":2,"language":"de","display":{"links":{"call":"javascript:alert(1)"}}}`)); err == nil {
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
	imp, err := s.PrepareImport([]byte(`{"language":"en","reflist":{"url":"http://example.com/old.csv"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := imp(); err != nil {
		t.Fatal(err)
	}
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
