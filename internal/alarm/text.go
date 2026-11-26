// Package alarm builds alarm mail texts (SPEC 7) and, in later steps, evaluates rules.
package alarm

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/units"
)

// Info carries everything the alarm mail shows. Pointers are nil when unknown.
type Info struct {
	RuleName  string
	Time      time.Time
	Callsign  string
	Hex       string
	Reg, Type string   // registration / aircraft type, if known
	HeightM   *float64 // flight altitude in m (as sent by the transponder)
	AltFt     *float64 // same altitude in ft
	DistKm    *float64
	Bearing   *float64 // degrees from house
	SpeedKmh  *float64
	ClimbMs   *float64 // m/s, negative = descending
	Squawk    string
	Lat, Lon  *float64
	BaseURL   string // e.g. http://adsbwatch.local:8090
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

// Name is the callsign or, if missing, the hex code.
func (i Info) Name() string {
	if i.Callsign != "" {
		return i.Callsign
	}
	return strings.ToUpper(i.Hex)
}

func berlin() *time.Location {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return time.UTC
	}
	return loc
}

// stamp is date and time (Europe/Berlin) in the format of the language.
func stamp(lang string, t time.Time) string {
	return t.In(berlin()).Format(i18n.T(lang, "fmt.datetime"))
}

// value is a metric value in the unit system, in the number format of the language.
func value(lang, system, kind string, v float64) string {
	return units.Format(system, kind, v, i18n.T(lang, "fmt.decimal"))
}

// Subject: ADS-B alert: <callsign/hex> – <altitude>, <distance>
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

// Body returns the plain-text mail body. The aviation units (ft, FL, kt) follow in
// brackets unless they already are the units of the system.
func Body(lang, system string, i Info) string {
	var rows [][2]string
	line := func(k, v string) { rows = append(rows, [2]string{k + ":", v}) }
	orUnknown := func(s string) string {
		if s == "" {
			return i18n.T(lang, "mail.unknown")
		}
		return s
	}
	line(i18n.T(lang, "mail.rule"), i.RuleName)
	line(i18n.T(lang, "mail.time"), stamp(lang, i.Time)+" "+i.Time.In(berlin()).Format("MST"))
	line(i18n.T(lang, "mail.callsign"), orUnknown(i.Callsign))
	line(i18n.T(lang, "mail.hex"), strings.ToUpper(i.Hex))
	if i.Reg != "" || i.Type != "" {
		line(i18n.T(lang, "mail.reg_type"), strings.TrimSpace(i.Reg+" "+i.Type))
	}
	alt := ""
	if i.HeightM != nil {
		ft := *i.HeightM / 0.3048
		if i.AltFt != nil {
			ft = *i.AltFt
		}
		var extra []string
		if units.Sym(system, "alt") != "ft" {
			extra = append(extra, fmt.Sprintf("%.0f ft", ft))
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
			"dir", Compass(lang, *i.Bearing), "deg", fmt.Sprintf("%.0f", *i.Bearing)))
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
		if *i.ClimbMs < 0 {
			s = i18n.T(lang, "mail.descending", "value", v)
		}
		line(i18n.T(lang, "mail.vrate"), s)
	}
	line(i18n.T(lang, "mail.squawk"), orUnknown(i.Squawk))

	// The label column is as wide as the longest label of this mail plus two.
	width := 0
	for _, r := range rows {
		if n := utf8.RuneCountInString(r[0]); n > width {
			width = n
		}
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%-*s %s\n", width+2, r[0], r[1])
	}
	b.WriteString("\n")
	if i.BaseURL != "" {
		url := fmt.Sprintf("%s/detail.html?hex=%s&ts=%d", strings.TrimRight(i.BaseURL, "/"), strings.ToLower(i.Hex), i.Time.UnixMilli())
		b.WriteString(i18n.T(lang, "mail.detail_link", "url", url) + "\n")
	}
	if i.Lat != nil && i.Lon != nil {
		url := fmt.Sprintf("https://www.openstreetmap.org/?mlat=%.5f&mlon=%.5f#map=13/%.5f/%.5f", *i.Lat, *i.Lon, *i.Lat, *i.Lon)
		b.WriteString(i18n.T(lang, "mail.map_link", "url", url) + "\n")
	}
	return b.String()
}
