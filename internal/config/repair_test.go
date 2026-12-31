package config

// Invalid settings at the start (SPEC 4).

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"adsbwatch/internal/i18n"
)

// openJSON writes content as config.json, opens it and checks what must always hold:
// the file is untouched and the settings in memory are valid.
func openJSON(t *testing.T, content string) *Store {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), content)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("%s: %v", content, err)
	}
	if len(s.Problems()) > 0 && readConfig(t, dir) != content {
		t.Errorf("%s: file changed", content)
	}
	c := s.Get()
	if p := c.Validate(); len(p) > 0 {
		t.Errorf("%s: still invalid: %v", content, p)
	}
	return s
}

func problemText(s *Store) string {
	var out []string
	for _, p := range s.Problems() {
		out = append(out, p.Error())
	}
	return strings.Join(out, " | ")
}

const head = `{"links_version":2,"language":"en","timezone":"",`

func rule(extra string) string {
	return head + `"alarm":{"rules":[{"name":"R","enabled":true,"radius_km":5,"height_from_m":0,"height_to_m":900,` + extra + `"lockout_min":30}]}}`
}

func TestInvalidValuesReplaced(t *testing.T) {
	def := Default()
	off := func(c Config) bool { return len(c.Alarm.Rules) == 1 && !c.Alarm.Rules[0].Enabled }
	noHouse := func(c Config) bool { return c.House.Lat == nil && c.House.Lon == nil }
	noSend := func(c Config) bool { return !c.Mail.Send }
	long := strings.Repeat("a", 600)
	for name, tc := range map[string]struct {
		file string
		ok   func(Config) bool
	}{
		"language":     {head[:len(head)-1] + `,"language":"xx"}`, func(c Config) bool { return c.Language == def.Language }},
		"units":        {head + `"units":"x"}`, func(c Config) bool { return c.Units == def.Units }},
		"timezone":     {head + `"timezone":"Nowhere/X"}`, func(c Config) bool { return c.Timezone == "" }},
		"receiver url": {head + `"receiver":{"url":"ftp://x","interval_sec":2}}`, func(c Config) bool { return c.Receiver.URL == def.Receiver.URL && c.Receiver.IntervalSec == 2 }},
		"interval":     {head + `"receiver":{"interval_sec":99}}`, func(c Config) bool { return c.Receiver.IntervalSec == 1 }},
		"offline":      {head + `"receiver":{"offline_minutes":0}}`, func(c Config) bool { return c.Receiver.OfflineMinutes == 5 }},
		"house both":   {head + `"house":{"lat":50}}`, noHouse},
		"house lat":    {head + `"house":{"lat":95,"lon":8}}`, noHouse},
		"house lon":    {head + `"house":{"lat":50,"lon":200}}`, noHouse},
		"elevation":    {head + `"house":{"lat":50,"lon":8,"elevation_m":10000}}`, func(c Config) bool { return c.HouseSet() && c.House.ElevationM == nil }},
		"zone radius":  {head + `"zone":{"radius_km":700,"height_to_m":900}}`, func(c Config) bool { return c.Zone.RadiusKm == 3 && c.Zone.HeightToM == 900 }},
		"zone height": {head + `"zone":{"radius_km":9,"height_from_m":900,"height_to_m":100}}`, func(c Config) bool {
			return c.Zone.RadiusKm == 9 && c.Zone.HeightFromM == 0 && c.Zone.HeightToM == 2000
		}},
		"zone entry": {head + `"zone":{"radius_km":9,"only":["DLH*","a b","D-HDSI","*"],"only_mil":true}}`, func(c Config) bool {
			return c.Zone.RadiusKm == 9 && c.Zone.Mil && reflect.DeepEqual(c.Zone.Only, []string{"DLH*", "D-HDSI"})
		}},
		"type zone entry": {head + `"zone":{"only":["EC35",5],"only_heli":true}}`, func(c Config) bool {
			return c.Zone.Heli && reflect.DeepEqual(c.Zone.Only, []string{"EC35"})
		}},
		"type zone entries": {head + `"zone":{"radius_km":9,"only":5,"only_gov":"x"}}`, func(c Config) bool { return c.Zone.RadiusKm == 9 && c.Zone.SelectsAll() }},
		"web port":          {head + `"web":{"port":80}}`, func(c Config) bool { return c.Web.Port == 8090 }},
		"db relative":       {head + `"database":{"path":"x.db"}}`, func(c Config) bool { return c.Database.Path == "" }},
		"db invalid":        {head + `"database":{"path":"/a\nb"}}`, func(c Config) bool { return c.Database.Path == "" }},
		"db folder":         {head + `"database":{"path":"/tmp/"}}`, func(c Config) bool { return c.Database.Path == "" }},
		"db limit":          {head + `"database":{"max_gb":11}}`, func(c Config) bool { return c.Database.MaxGB == 0 }},
		"type limit":        {head + `"database":{"path":"/x/y.db","max_gb":"5"}}`, func(c Config) bool { return c.Database.MaxGB == 0 && c.Database.Path == "/x/y.db" }},
		"too many urls": {head + `"reflist":{"urls":["http://a/1","http://a/2","http://a/3","http://a/4"]}}`,
			func(c Config) bool { return len(c.Reflist.URLs) == 3 }},
		"one bad url": {head + `"reflist":{"urls":["http://a/1","nonsense","http://a/2"]}}`,
			func(c Config) bool { return reflect.DeepEqual(c.Reflist.URLs, []string{"http://a/1", "http://a/2"}) }},
		"rule name":     {head + `"alarm":{"rules":[{"name":" ","enabled":true,"height_to_m":1}]}}`, off},
		"rule radius":   {strings.Replace(rule(``), `"radius_km":5`, `"radius_km":700`, 1), off},
		"rule height":   {strings.Replace(rule(``), `"height_to_m":900`, `"height_to_m":0`, 1), off},
		"rule category": {rule(`"category":"Z9",`), off},
		"rule hex":      {rule(`"hex":["z_z"],`), off},
		"rule einsatz":  {rule(`"einsatz":"x",`), off},
		"rule callsign": {rule(`"callsign":"DLH_1",`), off},
		"rule match":    {rule(`"match":["DLH*","a_b"],`), off},
		"type match":    {rule(`"match":["DLH*",5],"category":"A7",`), func(c Config) bool { return off(c) && c.Alarm.Rules[0].Category == "A7" }},
		"type old hex":  {rule(`"hex":5,"callsign":"DLH*",`), func(c Config) bool { return off(c) && c.Alarm.Rules[0].RadiusKm == 5 }},
		"rule lockout":  {strings.Replace(rule(``), `"lockout_min":30`, `"lockout_min":9999`, 1), off},
		"rule twice": {head + `"alarm":{"rules":[{"name":"R","enabled":true,"height_to_m":900},{"name":"r","enabled":true,"height_to_m":900}]}}`,
			func(c Config) bool { return c.Alarm.Rules[0].Enabled && !c.Alarm.Rules[1].Enabled }},
		"preset":   {head + `"mail":{"preset":"x"}}`, noSend},
		"server":   {head + `"mail":{"server":"a b"}}`, noSend},
		"port":     {head + `"mail":{"port":0,"server":"mail.example.com"}}`, func(c Config) bool { return !c.Mail.Send && c.Mail.Port == 587 && c.Mail.Server == "mail.example.com" }},
		"security": {head + `"mail":{"security":"x"}}`, noSend},
		"from":     {head + `"mail":{"from":"nope"}}`, noSend},
		"recipient": {head + `"mail":{"recipients":["a@example.com","nope","b@example.com"]}}`,
			func(c Config) bool {
				return c.Mail.Send && reflect.DeepEqual(c.Mail.Recipients, []string{"a@example.com", "b@example.com"})
			}},
		"max per hour": {head + `"mail":{"max_per_hour":0}}`, func(c Config) bool { return c.Mail.MaxPerHour == 20 }},
		"label name":   {head + `"display":{"labels":{"name":"x","extra":"type"}}}`, func(c Config) bool { return c.Display.Labels == Labels{Name: LabelCall, Extra: ExtraType} }},
		"label extra":  {head + `"display":{"labels":{"extra":"x"}}}`, func(c Config) bool { return c.Display.Labels.Extra == ExtraFL }},
		"link": {head + `"display":{"links":{"call":"javascript:alert(1)","reg":"http://a/` + long + `","hex":""}}}`,
			func(c Config) bool { return c.Display.Links == Links{Call: DefaultLinkCall, Reg: DefaultLinkReg} }},

		// wrong types, one per section
		"type language": {head + `"units":5}`, func(c Config) bool { return c.Units == def.Units }},
		"type receiver": {head + `"receiver":{"url":"http://192.168.1.10/x.json","interval_sec":"2"}}`, func(c Config) bool {
			return c.Receiver.IntervalSec == 1 && c.Receiver.URL == "http://192.168.1.10/x.json"
		}},
		"type house":    {head + `"house":{"lat":"50","lon":8}}`, noHouse},
		"type zone":     {head + `"zone":{"radius_km":"abc","height_to_m":900}}`, func(c Config) bool { return c.Zone.RadiusKm == 3 && c.Zone.HeightToM == 900 }},
		"type section":  {head + `"web":5,"zone":{"radius_km":9}}`, func(c Config) bool { return c.Web.Port == 8090 && c.Zone.RadiusKm == 9 }},
		"type database": {head + `"database":{"path":5}}`, func(c Config) bool { return c.Database.Path == "" }},
		"type reflist":  {head + `"reflist":{"urls":5},"zone":{"radius_km":9}}`, func(c Config) bool { return c.Zone.RadiusKm == 9 && len(c.Reflist.URLs) == 1 }},
		"type url entry": {head + `"reflist":{"urls":["http://a/1",5]}}`,
			func(c Config) bool { return reflect.DeepEqual(c.Reflist.URLs, []string{"http://a/1"}) }},
		"type mail":         {head + `"mail":{"port":"25","send":true}}`, noSend},
		"type mail section": {head + `"mail":[]}`, noSend},
		"type recipient": {head + `"mail":{"recipients":["a@example.com",5]}}`,
			func(c Config) bool { return reflect.DeepEqual(c.Mail.Recipients, []string{"a@example.com"}) }},
		"type link": {head + `"display":{"links":{"call":5,"reg":""}}}`,
			func(c Config) bool { return c.Display.Links.Call == DefaultLinkCall && c.Display.Links.Reg == "" }},
		"type rules": {head + `"alarm":{"rules":5,"system_alarms":false}}`, func(c Config) bool { return len(c.Alarm.Rules) == 0 && !c.Alarm.SystemAlarms }},
		"type one rule": {head + `"alarm":{"rules":[{"name":"A","enabled":true,"height_to_m":900},{"name":"B","enabled":true,"radius_km":"x","height_to_m":800},7]}}`,
			func(c Config) bool {
				r := c.Alarm.Rules
				return len(r) == 2 && r[0].Enabled && !r[1].Enabled && r[1].Name == "B" && r[1].HeightToM == 800
			}},
	} {
		s := openJSON(t, tc.file)
		if len(s.Problems()) == 0 {
			t.Errorf("%s: no problem reported", name)
		}
		if c := s.Get(); !tc.ok(c) {
			t.Errorf("%s: %+v (%s)", name, c, problemText(s))
		}
		for _, p := range s.Problems() {
			for _, lang := range i18n.Langs {
				if m := i18n.Msg(lang, p); m == "" || strings.Contains(m, "err.") {
					t.Errorf("%s: no text for %s: %q", name, lang, m)
				}
			}
		}
	}
}

func TestSeveralProblemsSaveClearsThem(t *testing.T) {
	const file = head + `"web":{"port":80},"zone":{"radius_km":700},"mail":{"server":""}}`
	s := openJSON(t, file)
	if n := len(s.Problems()); n != 3 {
		t.Fatalf("%d problems: %s", n, problemText(s))
	}
	c := s.Get()
	c.Web.Port = 80
	if err := s.Update(c); err == nil || len(s.Problems()) != 3 {
		t.Error("a rejected save must keep the problems")
	}
	c.Web.Port = 8090
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	if len(s.Problems()) != 0 {
		t.Error(problemText(s))
	}
	s2, err := Open(filepath.Dir(s.path))
	if err != nil || len(s2.Problems()) != 0 {
		t.Error("problems after saving", err)
	}
}

// A rule that is off is not checked, so that it cannot block saving anything else.
func TestDisabledRuleNotChecked(t *testing.T) {
	s := openJSON(t, head+`"alarm":{"rules":[{"name":"","enabled":false,"radius_km":9999}]}}`)
	if len(s.Problems()) != 0 {
		t.Fatal(problemText(s))
	}
	c := s.Get()
	if err := s.Update(c); err != nil {
		t.Fatal(err)
	}
	c.Alarm.Rules[0].Enabled = true
	if s.Update(c) == nil {
		t.Error("switched on, it must be checked")
	}
}

// Old links together with an invalid value: replaced in memory only.
func TestInvalidAndOldLinks(t *testing.T) {
	const file = `{"web":{"port":80},"display":{"links":{"call":"https://example.com/{call}"}},"mail_password":"old-secret","settings_password":"a:b"}`
	s := openJSON(t, file)
	if s.Get().Display.Links != DefaultDisplay().Links {
		t.Errorf("links: %+v", s.Get().Display.Links)
	}
	// Password changes touch only their own fields.
	if err := s.SetSettingsPassword(""); err != nil {
		t.Fatal(err)
	}
	f := readConfig(t, filepath.Dir(s.path))
	for _, want := range []string{`"port": 80`, "example.com", "old-secret"} {
		if !strings.Contains(f, want) {
			t.Errorf("lacks %q:\n%s", want, f)
		}
	}
	for _, gone := range []string{"settings_password", "links_version"} {
		if strings.Contains(f, gone) {
			t.Errorf("holds %q:\n%s", gone, f)
		}
	}
}

func TestInvalidKeepsOldSecretsFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, FileName), head+`"web":{"port":80}}`)
	writeFile(t, filepath.Join(dir, SecretsFileName), `{"mail_password":"test-secret"}`)
	s, err := Open(dir)
	if err != nil || s.MailPassword() != "test-secret" {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, SecretsFileName)); err != nil {
		t.Error("secrets.json is gone")
	}
}

func TestNotAnObjectStillFails(t *testing.T) {
	for _, file := range []string{`{`, `[1]`, `"x"`} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, FileName), file)
		if _, err := Open(dir); err == nil {
			t.Errorf("%s accepted", file)
		}
	}
}

func TestWebNames(t *testing.T) {
	s := openJSON(t, `{"language":"en","timezone":"UTC","links_version":2,"web":{"port":8090,"names":["adsb.example.com","http://x.example",5,"a_b","pi"]}}`)
	if got := s.Get().Web.Names; len(got) != 2 || got[0] != "adsb.example.com" || got[1] != "pi" {
		t.Errorf("names: %q", got)
	}
	if n := len(s.Problems()); n != 3 {
		t.Errorf("%d problems: %v", n, s.Problems())
	}
	c := s.Get()
	c.Web.Names = strings.Fields(strings.Repeat("a.example ", MaxWebNames+1))
	if s.Update(c) == nil {
		t.Error("too many names accepted")
	}
}

func TestByteOrderMark(t *testing.T) {
	s := openJSON(t, "\ufeff"+`{"language":"fr","timezone":"UTC","links_version":2,"web":{"port":80}}`)
	if s.Get().Language != "fr" || len(s.Problems()) != 1 {
		t.Errorf("%s, %v", s.Get().Language, s.Problems())
	}
	if err := s.SetSettingsPassword("test-pass"); err != nil {
		t.Error(err)
	}
	if _, err := s.Import([]byte("\ufeff" + `{"language":"de"}`)); err != nil {
		t.Error(err)
	}
	if _, err := s.Import([]byte(`{"zone":{"radius_km":"much"}}`)); err == nil || strings.Contains(err.Error(), "json:") || !strings.Contains(err.Error(), "zone.radius_km") {
		t.Errorf("wrong type: %v", err)
	}
}

func TestWebAddress(t *testing.T) {
	for a, want := range map[string]bool{"http://localhost:8080/data/aircraft.json": true, "https://[::1]:65535/a": true, "http://pi/a": true,
		"http://localhost:99999/a": false, "http://localhost:0/a": false, "http://:8080/a": false, "ftp://pi/a": false, "http://pi:x/a": false, "http://user:secret@pi/a": false, "http://user@pi/a": false, "": false} {
		if WebAddress(a) != want {
			t.Errorf("%q: %v", a, !want)
		}
	}
}

// The message says that the login is the reason, in every language, and does not repeat it.
func TestReceiverLoginRefused(t *testing.T) {
	for a, key := range map[string]string{"http://user:secret@192.168.1.10/data/aircraft.json": "err.cfg.receiver_login",
		"http://user:sec%ret@192.168.1.10/a": "err.cfg.receiver_login", "http://user:sec/ret@192.168.1.10/a": "err.cfg.receiver_login",
		"user:secret@192.168.1.10/a": "err.cfg.receiver_login", "ftp://192.168.1.10/a": "err.cfg.receiver_url"} {
		s := openJSON(t, `{"receiver":{"url":"`+a+`"}}`)
		p := s.Problems()
		if len(p) != 1 || p[0].(*i18n.Error).Key != key || s.Get().Receiver.URL != Default().Receiver.URL {
			t.Errorf("%s: %v, %s", a, p, s.Get().Receiver.URL)
			continue
		}
		if f := (&ValidationError{Problems: p}).Fields(); f[0] != "receiver.url" {
			t.Errorf("%s: field %q", a, f)
		}
		texts := map[string]bool{}
		for _, l := range i18n.Langs {
			text := i18n.Unpack(l, i18n.Pack(p[0]))
			if texts[text] = true; strings.Contains(text, "sec") {
				t.Errorf("%s: %s", l, text)
			}
		}
		if len(texts) != len(i18n.Langs) {
			t.Errorf("%s: %d texts for %d languages", a, len(texts), len(i18n.Langs))
		}
	}
}

// Loading an aircraft list saves its addresses, nothing else: what the file holds otherwise is still there to be
// repaired, and the page goes on naming it.
func TestChangeFieldKeepsInvalidValues(t *testing.T) {
	s := openJSON(t, `{"web":{"port":80},"database":{"max_gb":99},"reflist":{"urls":["ftp://example.com/a"]}}`)
	if n := len(s.Problems()); n != 3 {
		t.Fatalf("%d problems", n)
	}
	if err := s.ChangeField("reflist.urls", func(c *Config) { c.Reflist.URLs = []string{"http://example.com/new.csv"} }); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeField("reflist.urls", func(c *Config) { c.Reflist.URLs = []string{"file:///x"} }); err == nil {
		t.Error("invalid address saved")
	}
	f := readConfig(t, filepath.Dir(s.path))
	if !strings.Contains(f, `"port": 80`) || !strings.Contains(f, `"max_gb": 99`) || !strings.Contains(f, "new.csv") || strings.Contains(f, "ftp:") {
		t.Errorf("file:\n%s", f)
	}
	if n := len(s.Problems()); n != 2 || s.Get().Web.Port != 8090 {
		t.Errorf("%d problems left, port %d", n, s.Get().Web.Port)
	}
	if err := s.Update(s.Get()); err != nil || len(s.Problems()) != 0 {
		t.Errorf("saved: %v, %v", err, s.Problems())
	}
}
