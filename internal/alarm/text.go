// Package alarm builds alarm mail texts (SPEC 7) and, in later steps, evaluates rules.
package alarm

import (
	"fmt"
	"html/template"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"adsbwatch/internal/config"
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/units"
)

// Info carries everything the alarm mail shows. Pointers are nil when unknown.
type Info struct {
	RuleName string
	// Time is shown as it is: the caller puts it into the configured zone.
	Time      time.Time
	Callsign  string
	Hex       string
	Reg, Type string // registration / aircraft type, if known
	Operator  string
	// Mission classification (einsatz.Classify): code and reason codes, empty if none.
	Einsatz, EinsatzGrund string
	HeightM               *float64 // flight altitude in m (as sent by the transponder)
	AltFt                 *float64 // same altitude in ft
	DistKm                *float64
	Bearing               *float64 // degrees from house
	SpeedKmh              *float64
	ClimbMs               *float64 // m/s, negative = descending
	Squawk                string
	BaseURL               string // e.g. http://192.168.1.10:8090
}

// Compass returns the 16-point compass name for a bearing in degrees in the given language.
func Compass(lang string, deg float64) string {
	d := math.Mod(deg, 360)
	if d < 0 {
		d += 360
	}
	names := strings.Fields(i18n.T(lang, "mail.compass"))
	return names[int(math.Floor(d/22.5+0.5))%16]
}

// Name is "callsign / registration", otherwise whichever of the two is known, otherwise
// the hex code. If both are the same apart from hyphens and case, it is the registration.
func (i Info) Name() string {
	plain := func(s string) string { return strings.ReplaceAll(s, "-", "") }
	switch {
	case i.Callsign != "" && i.Reg != "":
		if strings.EqualFold(plain(i.Callsign), plain(i.Reg)) {
			return i.Reg
		}
		return i.Callsign + " / " + i.Reg
	case i.Reg != "":
		return i.Reg
	}
	return i.callsignOrHex()
}

func (i Info) callsignOrHex() string {
	if i.Callsign != "" {
		return i.Callsign
	}
	return strings.ToUpper(i.Hex)
}

// missionKeys maps the codes of einsatz.Classify to their texts.
var missionKeys = map[string]string{
	einsatz.Mil: "mission.mil", einsatz.MilMaybe: "mission.mil_maybe",
	einsatz.Gov: "mission.gov", einsatz.GovMaybe: "mission.gov_maybe",
}

// stamp is date and time in the format of the language, in the zone of t.
func stamp(lang string, t time.Time) string {
	return t.Format(i18n.T(lang, "fmt.datetime"))
}

// value is a metric value in the unit system, in the number format of the language.
func value(lang, system, kind string, v float64) string {
	return units.Format(system, kind, v, i18n.T(lang, "fmt.decimal"), thousands(lang))
}

// Subject: ADS-B alert: <name> – <altitude>, <distance>
func Subject(lang, system string, i Info) string {
	h, d := "? "+units.Sym(system, "alt"), "? "+units.Sym(system, "dist")
	if i.HeightM != nil {
		h = value(lang, system, "alt", *i.HeightM)
	}
	if i.DistKm != nil {
		d = value(lang, system, "dist", *i.DistKm)
	}
	return i18n.T(lang, "mail.subject", "name", i.Name(), "alt", h, "dist", d)
}

// mailRow is one line of the alarm mail; Href is empty without a link.
type mailRow struct{ Label, Value, Href string }

// What a placeholder of a link template may be filled with, as in the web interface
// (static/extlinks.js). A hex code with a leading "~" is not an ICAO address.
var (
	linkCallRe = regexp.MustCompile(`^[A-Z0-9]{1,8}$`)
	linkRegRe  = regexp.MustCompile(`^[A-Za-z0-9-]{1,10}$`)
	linkHexRe  = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)
	linkPartRe = regexp.MustCompile(`\{(call|reg|hex|HEX)\}`)
)

// linkAddress fills a link template (display.links); "" if it is empty, lacks a value or
// is not http(s).
func linkAddress(tpl string, i Info) string {
	valid := func(re *regexp.Regexp, v string) string {
		if re.MatchString(v) {
			return v
		}
		return ""
	}
	hex := valid(linkHexRe, i.Hex)
	values := map[string]string{
		"{call}": valid(linkCallRe, strings.ToUpper(strings.TrimSpace(i.Callsign))),
		"{reg}":  valid(linkRegRe, i.Reg),
		"{hex}":  strings.ToLower(hex),
		"{HEX}":  strings.ToUpper(hex),
	}
	missing := false
	out := linkPartRe.ReplaceAllStringFunc(tpl, func(m string) string {
		if values[m] == "" {
			missing = true
		}
		return url.QueryEscape(values[m])
	})
	if out == "" || missing {
		return ""
	}
	if u, err := url.Parse(out); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return out
}

// mailRows is the content of the alarm mail, the same for text and HTML. The aviation
// units (ft, FL, kt) follow in brackets unless they already are the units of the system.
func mailRows(lang, system string, i Info, links config.Links) []mailRow {
	var rows []mailRow
	line := func(k, v string) { rows = append(rows, mailRow{Label: k, Value: v}) }
	// A value that is not known is never a link.
	linked := func(k, v, tpl string) {
		if v == "" {
			line(k, i18n.T(lang, "mail.unknown"))
			return
		}
		rows = append(rows, mailRow{Label: k, Value: v, Href: linkAddress(tpl, i)})
	}
	orUnknown := func(s string) string {
		if s == "" {
			return i18n.T(lang, "mail.unknown")
		}
		return s
	}
	line(i18n.T(lang, "mail.rule"), i.RuleName)
	line(i18n.T(lang, "mail.time"), stamp(lang, i.Time)+" "+i.Time.Format("MST"))
	linked(i18n.T(lang, "mail.callsign"), i.Callsign, links.Call)
	linked(i18n.T(lang, "mail.registration"), i.Reg, links.Reg)
	if i.Type != "" {
		line(i18n.T(lang, "mail.type"), i.Type)
	}
	if i.Operator != "" {
		line(i18n.T(lang, "mail.operator"), i.Operator)
	}
	if k := missionKeys[i.Einsatz]; k != "" {
		line(i18n.T(lang, "mail.mission"), i18n.T(lang, k))
	}
	linked(i18n.T(lang, "mail.hex"), strings.ToUpper(i.Hex), links.Hex)
	alt := ""
	if i.HeightM != nil {
		ft := *i.HeightM / 0.3048
		if i.AltFt != nil {
			ft = *i.AltFt
		}
		var extra []string
		if units.Sym(system, "alt") != "ft" {
			extra = append(extra, units.Format(units.Aviation, "alt", ft*0.3048, "", thousands(lang)))
		}
		if ft >= 1000 {
			extra = append(extra, fmt.Sprintf("FL%03.0f", ft/100))
		}
		alt = value(lang, system, "alt", *i.HeightM)
		if len(extra) > 0 {
			alt += " (" + strings.Join(extra, ", ") + ")"
		}
	}
	line(i18n.T(lang, "mail.altitude"), orUnknown(alt))
	if i.DistKm != nil {
		line(i18n.T(lang, "mail.distance"), value(lang, system, "dist", *i.DistKm))
	}
	if i.Bearing != nil {
		line(i18n.T(lang, "mail.bearing"), i18n.T(lang, "mail.bearing_value",
			"dir", Compass(lang, *i.Bearing), "deg", fmt.Sprintf("%.0f", math.Mod(math.Round(*i.Bearing), 360))))
	}
	if i.SpeedKmh != nil {
		speed := value(lang, system, "speed", *i.SpeedKmh)
		if units.Sym(system, "speed") != "kt" {
			speed += fmt.Sprintf(" (%.0f kt)", *i.SpeedKmh/1.852)
		}
		line(i18n.T(lang, "mail.speed"), speed)
	}
	if i.ClimbMs != nil {
		v := value(lang, system, "vrate", math.Abs(*i.ClimbMs))
		s := i18n.T(lang, "mail.climbing", "value", v)
		if v == value(lang, system, "vrate", 0) {
			s = i18n.T(lang, "mail.level")
		} else if *i.ClimbMs < 0 {
			s = i18n.T(lang, "mail.descending", "value", v)
		}
		line(i18n.T(lang, "mail.vrate"), s)
	}
	line(i18n.T(lang, "mail.squawk"), orUnknown(i.Squawk))

	return rows
}

// detailURL is the address of the details page on this device; "" without one.
func detailURL(i Info) string {
	if i.BaseURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/detail.html?hex=%s&ts=%d", strings.TrimRight(i.BaseURL, "/"), strings.ToLower(i.Hex), i.Time.UnixMilli())
}

// Body returns the plain-text mail body.
func Body(lang, system string, i Info) string {
	var b strings.Builder
	for _, r := range mailRows(lang, system, i, config.Links{}) {
		b.WriteString(r.Label + ": " + r.Value + "\n")
	}
	b.WriteString("\n")
	if u := detailURL(i); u != "" {
		b.WriteString(i18n.T(lang, "mail.detail_link", "url", u) + "\n")
	}
	return b.String()
}

// The HTML version looks like the text mail: no colours, frames or pictures, only an
// invisible table that puts the values below each other.
var alarmHTML = template.Must(template.New("alarm").Parse(`<!DOCTYPE html>
<html lang="{{.Lang}}">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"></head>
<body style="font-family:sans-serif">
<table role="presentation" cellpadding="0" cellspacing="0" border="0">
{{range .Rows}}<tr><td style="padding:0 16px 0 0;vertical-align:top;white-space:nowrap">{{.Label}}:</td><td style="vertical-align:top">{{if .Href}}<a href="{{.Href}}">{{.Value}}</a>{{else}}{{.Value}}{{end}}</td></tr>
{{end}}</table>
{{if .Detail}}<p>{{.Before}}<a href="{{.Detail}}">{{.Detail}}</a>{{.After}}</p>
{{end}}</body>
</html>
`))

// HTML returns the HTML mail body: the same lines as Body, with the external links of
// the settings behind callsign, registration and hex code.
func HTML(lang, system string, i Info, links config.Links) string {
	data := struct {
		Lang                  string
		Rows                  []mailRow
		Detail, Before, After string
	}{Lang: lang, Rows: mailRows(lang, system, i, links), Detail: detailURL(i)}
	if data.Detail != "" { // the text around the address, split at a mark
		parts := strings.SplitN(i18n.T(lang, "mail.detail_link", "url", "\x00"), "\x00", 2)
		data.Before = parts[0]
		if len(parts) == 2 {
			data.After = parts[1]
		}
	}
	var b strings.Builder
	if err := alarmHTML.Execute(&b, data); err != nil {
		return "" // the mail then goes out as text only
	}
	return b.String()
}
