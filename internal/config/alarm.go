package config

import (
	"net/mail"
	"regexp"
	"strings"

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
	Hex           []string `json:"hex"`            // 6-digit hex codes; empty = any
	Callsign      string   `json:"callsign"`       // pattern with "*"; empty = any
	EmergencyOnly bool     `json:"emergency_only"` // squawk 7500/7600/7700 only
	Einsatz       string   `json:"einsatz"`        // one of the Einsatz* filters; empty = any
	LockoutMin    int      `json:"lockout_min"`    // minimum minutes between mails per aircraft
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

// MailPresets returns server settings for a preset name (ok=false for "custom"/unknown).
func MailPresets(name string) (server string, port int, security string, ok bool) {
	switch name {
	case "web.de":
		return "smtp.web.de", 587, "starttls", true
	case "gmx":
		return "mail.gmx.net", 587, "starttls", true
	}
	return "", 0, "", false
}

var hexRe = regexp.MustCompile(`^[0-9a-f]{6}$`)
var categoryRe = regexp.MustCompile(`^[A-D][0-7]$`)

// NormalizeHex lower-cases and trims a hex code.
func NormalizeHex(h string) string { return strings.ToLower(strings.TrimSpace(h)) }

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
			add(off, "err.rule.name_missing", "rule", n)
		} else {
			n = i18n.E("err.rule.named", "name", r.Name)
			if seen[strings.ToLower(r.Name)] {
				add(off, "err.rule.name_twice", "rule", n)
			}
			seen[strings.ToLower(r.Name)] = true
		}
		if r.RadiusKm < 0 || r.RadiusKm > MaxRadiusKm {
			add(off, "err.rule.radius", "rule", n)
		}
		if r.HeightFromM >= r.HeightToM {
			add(off, "err.rule.height", "rule", n)
		}
		if r.Category != "" && !categoryRe.MatchString(strings.ToUpper(r.Category)) {
			add(off, "err.rule.category", "rule", n)
		}
		for _, h := range r.Hex {
			if !hexRe.MatchString(NormalizeHex(h)) {
				add(off, "err.rule.hex", "rule", n, "hex", h)
			}
		}
		switch r.Einsatz {
		case "", EinsatzMil, EinsatzGov, EinsatzAny:
		default:
			add(off, "err.rule.einsatz", "rule", n)
		}
		if len(r.Callsign) > 8 {
			add(off, "err.rule.callsign", "rule", n)
		}
		if r.LockoutMin < 0 || r.LockoutMin > 1440 {
			add(off, "err.rule.lockout", "rule", n)
		}
	}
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
