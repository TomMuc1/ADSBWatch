package config

import (
	"encoding/json"
	"net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	"adsbwatch/internal/i18n"
)

// AlarmRule is one alarm rule (SPEC 7). Zone is relative to the house, height is the flight altitude in m.
type AlarmRule struct {
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	RadiusKm      float64  `json:"radius_km"`
	HeightFromM   float64  `json:"height_from_m"`
	HeightToM     float64  `json:"height_to_m"`
	Category      string   `json:"category"`       // e.g. "A7" (helicopter); empty = any
	Match         []string `json:"match"`          // entries of selection.Match, one must fit; empty = any
	EmergencyOnly bool     `json:"emergency_only"` // squawk 7500/7600/7700 only
	Einsatz       string   `json:"einsatz"`        // one of the Einsatz* filters; empty = any
	LockoutMin    int      `json:"lockout_min"`    // minimum minutes between mails per aircraft
	Store         bool     `json:"store"`          // its alerts store the flight outside the storage zone and the selection, too
}

// UnmarshalJSON also reads the rules of versions before 2.0 (config.json, backups, pages that are
// still open), which had a callsign pattern and hex codes in place of match. A rule with both
// keeps the hex codes: as entries either would be enough, which would mean more mails. Without "store"
// it is on: before 2.1 every alert stored the flight. After an
// error r holds what could be read.
func (r *AlarmRule) UnmarshalJSON(b []byte) error {
	type plain AlarmRule // without this method
	var raw struct {
		plain
		Match    *[]string `json:"match"`
		Hex      []string  `json:"hex"`
		Callsign string    `json:"callsign"`
	}
	raw.Store = true
	err := json.Unmarshal(b, &raw)
	*r = AlarmRule(raw.plain)
	switch {
	case raw.Match != nil:
		r.Match = *raw.Match
	case len(raw.Hex) > 0:
		r.Match = raw.Hex
	case strings.Trim(raw.Callsign, "* ") != "": // "*" was any callsign
		r.Match = []string{strings.TrimSpace(raw.Callsign)}
	}
	r.Match = nonEmpty(r.Match)
	return err
}

// Values of AlarmRule.Einsatz. Uncertain classifications ("mil?", "gov?") count as well.
const (
	EinsatzMil = "mil"
	EinsatzGov = "gov"
	EinsatzAny = "any" // military or authority
)

// Alarm groups the rules and the system alarms.
type Alarm struct {
	Rules        []AlarmRule `json:"rules"`
	SystemAlarms bool        `json:"system_alarms"` // receiver offline/online, database unreachable
	// Reception reports a reception clearly worse than usual, ReceptionMail also by mail. Independent of SystemAlarms.
	Reception     bool `json:"reception"`
	ReceptionMail bool `json:"reception_mail"`
}

// Mail settings (SPEC 4). The password is stored in config.json next to it, never in this struct.
type Mail struct {
	Send       bool     `json:"send"`   // false: alarms are only logged; the test mail still works
	Preset     string   `json:"preset"` // "web.de", "gmx", "custom"
	Server     string   `json:"server"`
	Port       int      `json:"port"`
	Security   string   `json:"security"` // "none", "starttls", "tls"
	User       string   `json:"user"`
	From       string   `json:"from"`
	Recipients []string `json:"recipients"`
	MaxPerHour int      `json:"max_per_hour"`
	Weekly     bool     `json:"weekly"` // summary of the previous week on Monday morning
}

// Sender returns the From address: the configured one, else the user name if it is an address.
func (m Mail) Sender() string {
	if m.From != "" {
		return m.From
	}
	if strings.Contains(m.User, "@") {
		return m.User
	}
	return ""
}

var categoryRe = regexp.MustCompile(`^[A-D][0-7]$`)

// check tests the enabled rules; a rule that is switched off may hold anything until it
// is switched on. The correction of an invalid rule is to switch it off.
func (a *Alarm) check(add problemFunc) {
	seen := map[string]bool{}
	for i, r := range a.Rules {
		if !r.Enabled {
			continue
		}
		i := i
		off := func() { a.Rules[i].Enabled = false }
		n := i18n.E("err.rule.number", "n", i+1)
		if strings.TrimSpace(r.Name) == "" {
			add(off, "err.rule.name_missing", "rule", n, "index", i)
		} else {
			n = i18n.E("err.rule.named", "name", r.Name)
			if seen[strings.ToLower(r.Name)] {
				add(off, "err.rule.name_twice", "rule", n, "index", i)
			}
			seen[strings.ToLower(r.Name)] = true
		}
		if r.RadiusKm < 0 || r.RadiusKm > MaxRadiusKm {
			add(off, "err.rule.radius", "rule", n, "index", i)
		}
		if r.HeightFromM >= r.HeightToM {
			add(off, "err.rule.height", "rule", n, "index", i)
		}
		if r.Category != "" && !categoryRe.MatchString(strings.ToUpper(r.Category)) {
			add(off, "err.rule.category", "rule", n, "index", i)
		}
		_, bad := splitEntries(r.Match)
		for _, b := range bad {
			add(off, "err.selection.entry", "where", n, "entry", b, "index", i)
		}
		switch r.Einsatz {
		case "", EinsatzMil, EinsatzGov, EinsatzAny:
		default:
			add(off, "err.rule.einsatz", "rule", n, "index", i)
		}
		if r.LockoutMin < 0 || r.LockoutMin > 1440 {
			add(off, "err.rule.lockout", "rule", n, "index", i)
		}
	}
}

// maxRuleName is the length of the name of a rule, in characters.
const maxRuleName = 60

// checkNew tests what is only refused for rules that were not there before.
func (a *Alarm) checkNew(before Alarm) (e []error) {
	known := map[string]bool{}
	for _, r := range before.Rules {
		known[r.Name] = true
	}
	for i, r := range a.Rules {
		if !known[r.Name] && utf8.RuneCountInString(r.Name) > maxRuleName {
			e = append(e, i18n.E("err.rule.name_long", "rule", i18n.E("err.rule.number", "n", i+1), "max", maxRuleName, "index", i))
		}
		if !known[r.Name] && reservedRules[strings.ToLower(strings.TrimSpace(r.Name))] {
			e = append(e, i18n.E("err.rule.name_reserved", "rule", i18n.E("err.rule.named", "name", r.Name), "index", i))
		}
	}
	return e
}

// reservedRules are the names under which the alert log keeps the mails that belong to no rule.
var reservedRules = map[string]bool{"summary": true, "system": true, "digest": true}

// SameAccount reports whether mails still go to the same server with the same user, in the same way.
func (m Mail) SameAccount(o Mail) bool {
	return m.Server == o.Server && m.Port == o.Port && m.Security == o.Security && m.User == o.User
}

// checkNew refuses a new account that cannot work: a password is never sent unencrypted, except to this computer.
func (m Mail) checkNew(before Mail) []error {
	local := m.Server == "localhost" || m.Server == "127.0.0.1" || m.Server == "::1"
	if m.Security == "none" && m.User != "" && !local && !m.SameAccount(before) {
		return []error{i18n.E("err.mail.plain_user")}
	}
	return nil
}

// check reports invalid mail settings. If it is unclear where or how to send, mails are
// switched off, so that the password never goes to a wrong server.
func (m *Mail) check(add problemFunc) {
	def := Default().Mail
	send := func(fix func()) func() {
		return func() {
			fix()
			m.Send = false
		}
	}
	switch m.Preset {
	case "web.de", "gmx", "custom":
	default:
		add(send(func() { m.Preset = def.Preset }), "err.mail.preset")
	}
	if strings.TrimSpace(m.Server) == "" || strings.ContainsAny(m.Server, " /:") {
		add(send(func() { m.Server = def.Server }), "err.mail.server")
	}
	if m.Port < 1 || m.Port > 65535 {
		add(send(func() { m.Port = def.Port }), "err.mail.port")
	}
	switch m.Security {
	case "none", "starttls", "tls":
	default:
		add(send(func() { m.Security = def.Security }), "err.mail.security")
	}
	if m.From != "" {
		if _, err := mail.ParseAddress(m.From); err != nil {
			add(send(func() { m.From = def.From }), "err.mail.from")
		}
	}
	good := []string{}
	var bad []string
	for _, r := range m.Recipients {
		if a, err := mail.ParseAddress(r); err != nil || a.Address != strings.TrimSpace(r) {
			bad = append(bad, r)
		} else {
			good = append(good, r)
		}
	}
	for _, r := range bad {
		add(func() { m.Recipients = good }, "err.mail.recipient", "address", r)
	}
	if m.MaxPerHour < 1 || m.MaxPerHour > 1000 {
		add(func() { m.MaxPerHour = def.MaxPerHour }, "err.mail.max_per_hour")
	}
}
