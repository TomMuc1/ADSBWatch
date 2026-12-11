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

func (a Alarm) validate(add func(string, ...interface{})) {
	seen := map[string]bool{}
	for i, r := range a.Rules {
		n := i18n.E("err.rule.number", "n", i+1)
		if strings.TrimSpace(r.Name) == "" {
			add("err.rule.name_missing", "rule", n)
		} else {
			n = i18n.E("err.rule.named", "name", r.Name)
			if seen[strings.ToLower(r.Name)] {
				add("err.rule.name_twice", "rule", n)
			}
			seen[strings.ToLower(r.Name)] = true
		}
		if r.RadiusKm < 0.1 || r.RadiusKm > MaxRadiusKm {
			add("err.rule.radius", "rule", n)
		}
		if r.HeightFromM >= r.HeightToM {
			add("err.rule.height", "rule", n)
		}
		if r.HeightFromM < -MaxHeightM || r.HeightToM > MaxHeightM {
			add("err.rule.height_max", "rule", n)
		}
		if r.Category != "" && !categoryRe.MatchString(strings.ToUpper(r.Category)) {
			add("err.rule.category", "rule", n)
		}
		for _, h := range r.Hex {
			if !hexRe.MatchString(NormalizeHex(h)) {
				add("err.rule.hex", "rule", n, "hex", h)
			}
		}
		switch r.Einsatz {
		case "", EinsatzMil, EinsatzGov, EinsatzAny:
		default:
			add("err.rule.einsatz", "rule", n)
		}
		if len(r.Callsign) > 8 {
			add("err.rule.callsign", "rule", n)
		}
		if r.LockoutMin < 0 || r.LockoutMin > 1440 {
			add("err.rule.lockout", "rule", n)
		}
	}
}

func (m Mail) validate(add func(string, ...interface{})) {
	switch m.Preset {
	case "web.de", "gmx", "custom":
	default:
		add("err.mail.preset")
	}
	if strings.TrimSpace(m.Server) == "" || strings.ContainsAny(m.Server, " /:") {
		add("err.mail.server")
	}
	if m.Port < 1 || m.Port > 65535 {
		add("err.mail.port")
	}
	switch m.Security {
	case "none", "starttls", "tls":
	default:
		add("err.mail.security")
	}
	if m.From != "" {
		if _, err := mail.ParseAddress(m.From); err != nil {
			add("err.mail.from")
		}
	}
	for _, r := range m.Recipients {
		if a, err := mail.ParseAddress(r); err != nil || a.Address != strings.TrimSpace(r) {
			add("err.mail.recipient", "address", r)
		}
	}
	if m.MaxPerHour < 1 || m.MaxPerHour > 1000 {
		add("err.mail.max_per_hour")
	}
}
