package config

import (
	"net/url"
	"strings"
	"unicode"

	"adsbwatch/internal/i18n"
)

// Display holds the display settings of the web interface (SPEC 4, "Display").
type Display struct {
	Labels Labels `json:"labels"`
	Links  Links  `json:"links"`
}

// Labels describes the aircraft labels on the map.
type Labels struct {
	// Name shown in the first line: callsign, registration or hex code.
	Name string `json:"name"`
	// Extra behind the name: nothing, flight level or type.
	Extra string `json:"extra"`
}

// Links holds the address templates of the external links behind callsign,
// registration and hex code. An empty template means no link. The placeholders
// are {call}, {reg}, {hex} (lower case) and {HEX} (upper case).
type Links struct {
	Call string `json:"call"`
	Reg  string `json:"reg"`
	Hex  string `json:"hex"`
}

// linksVersion marks the generation of the default link templates in config.json
// (links_version). Stored settings without it, or with a lower one, get all three links
// replaced by the defaults once. Raise it only to replace them again on purpose.
const linksVersion = 2

// Default link templates.
const (
	DefaultLinkCall = "https://www.flightradar24.com/{call}"
	DefaultLinkReg  = "https://flightaware.com/live/flight/{reg}"
	DefaultLinkHex  = "https://globe.adsbexchange.com/?icao={hex}"
)

// Values of Labels.Name.
const (
	LabelCall = "call"
	LabelReg  = "reg"
	LabelHex  = "hex"
)

// Values of Labels.Extra.
const (
	ExtraNone = "none"
	ExtraFL   = "fl"
	ExtraType = "type"
)

// DefaultDisplay returns the built-in display settings.
func DefaultDisplay() Display {
	return Display{
		Labels: Labels{Name: LabelCall, Extra: ExtraFL},
		Links:  Links{Call: DefaultLinkCall, Reg: DefaultLinkReg, Hex: DefaultLinkHex},
	}
}

func (d *Display) check(add problemFunc) {
	def := DefaultDisplay()
	switch d.Labels.Name {
	case LabelCall, LabelReg, LabelHex:
	default:
		add(func() { d.Labels.Name = def.Labels.Name }, "err.cfg.label_name")
	}
	switch d.Labels.Extra {
	case ExtraNone, ExtraFL, ExtraType:
	default:
		add(func() { d.Labels.Extra = def.Labels.Extra }, "err.cfg.label_extra")
	}
	for _, l := range []struct {
		field    string
		template *string
		fallback string
	}{
		{"call", &d.Links.Call, def.Links.Call}, {"reg", &d.Links.Reg, def.Links.Reg}, {"hex", &d.Links.Hex, def.Links.Hex},
	} {
		if reason := linkProblem(*l.template); reason != "" {
			add(func() { *l.template = l.fallback }, "err.cfg.link",
				"field", i18n.E("settings.display.name."+l.field), "reason", i18n.E("err.cfg.link."+reason))
		}
	}
}

const maxLinkBytes = 500

// linkSamples fills every known placeholder with a typical value.
var linkSamples = strings.NewReplacer("{call}", "ABC123", "{reg}", "D-ABCD", "{hex}", "3c6444", "{HEX}", "3C6444")

// linkProblem returns "" for a usable template, else the reason (suffix of an err.cfg.link.* text).
// Only http and https are allowed, so that a template (also one from a restored
// backup) can never run script in the web interface.
func linkProblem(t string) string {
	if t == "" {
		return ""
	}
	if len(t) > maxLinkBytes {
		return "long"
	}
	if strings.IndexFunc(t, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "chars"
	}
	s := linkSamples.Replace(t)
	if strings.ContainsAny(s, "{}") {
		return "placeholder"
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return "host"
	case u.Scheme != "http" && u.Scheme != "https":
		return "scheme"
	case u.Hostname() == "" || u.User != nil:
		return "host"
	}
	return ""
}
