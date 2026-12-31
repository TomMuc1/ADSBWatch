package alarm

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/clock"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/units"
)

// MailIcon is the app icon in the head of the weekly mail (64 px, built by tools/favicon).
//
//go:embed mail_icon.png
var MailIcon []byte

//go:embed weekmail.html
var weekMailHTML string

var weekMailTmpl = template.Must(template.New("week").Parse(weekMailHTML))

// mailIconCID is the Content-ID of MailIcon.
const mailIconCID = "icon@adsbwatch"

// Limits for red values in the weekly mail (SPEC 7).
const (
	weekHotC       = 70 // temperature from this value on
	weekMaxMissing = time.Hour
)

// nbsp keeps a number and its unit together, in the HTML and in the text.
const nbsp = " "

type weekTile struct{ Label, Value, Sub string }

type weekBar struct {
	Value, Day string
	H          int // px, 0 = no bar
	Top        bool
}

type weekItem struct{ When, What, Kind string }

type weekRow struct {
	Label, Value string
	Red, Last    bool
}

type weekDevice struct {
	Title string
	Rows  []weekRow
}

// weekView is the weekly mail ready to print: every text is translated and formatted.
type weekView struct {
	Lang, Title, Head, Period, Intro string
	Icon                             template.URL

	TileRows [2][2]weekTile

	PerDay   string
	PassBars []weekBar

	ItemsTitle string
	Items      []weekItem
	ItemsEnd   string // "and n more alerts" or "no missions or alerts"

	RecTitle   string
	RecTiles   []weekTile
	ReachLabel string
	ReachValue string
	ReachRed   bool
	RangeTitle string
	RangeBars  []weekBar // nil without any value

	DevTitle string
	Devices  []weekDevice

	Button string
	URL    template.URL // "" = no button

	Footer []string
}

// weekFmt formats numbers, dates and units in one language and unit system.
type weekFmt struct {
	lang, system string
	loc          *time.Location
	dec, sep     string
	days, months []string
}

// thousands is the separator between groups of digits; fmt.thousands is "1,000" in the format of the language.
func thousands(lang string) string {
	return strings.TrimSuffix(strings.TrimPrefix(i18n.T(lang, "fmt.thousands"), "1"), "000")
}

func newWeekFmt(lang, system string, loc *time.Location) weekFmt {
	return weekFmt{lang: lang, system: system, loc: loc,
		dec:  i18n.T(lang, "fmt.decimal"),
		sep:  thousands(lang),
		days: strings.Fields(i18n.T(lang, "fmt.weekdays")), months: strings.Fields(i18n.T(lang, "fmt.months"))}
}

// num formats v with digits decimals and grouped thousands.
func (f weekFmt) num(v float64, digits int) string {
	s := strconv.FormatFloat(v, 'f', digits, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole, frac = s[:i], f.dec+s[i+1:]
	}
	if neg {
		return "-" + units.Group(whole, f.sep) + frac
	}
	return units.Group(whole, f.sep) + frac
}

func (f weekFmt) count(n int) string { return f.big(float64(n)) }

// big formats a count: below one million in full, above with three significant digits and the
// abbreviation of the language ("11,7 Mio.", "1,04 Mrd."); the same rule as I18N.abbr in the pages.
func (f weekFmt) big(v float64) string {
	v = math.Round(v)
	if math.Abs(v) < 1e6 {
		return f.num(v, 0)
	}
	digits := func(x float64) int {
		switch a := math.Abs(x); {
		case a >= 100:
			return 0
		case a >= 10:
			return 1
		}
		return 2
	}
	round := func(x float64) float64 {
		p := math.Pow(10, float64(digits(x)))
		return math.Round(x*p) / p
	}
	key, x := "fmt.million", v/1e6
	r := round(x)
	if math.Abs(v) >= 1e9 || math.Abs(r) >= 1000 {
		key, x = "fmt.billion", v/1e9
		r = round(x)
	}
	return i18n.T(f.lang, key, "n", f.num(r, digits(r)))
}

// dist is a distance in metres in the unit of the interface, without decimals.
func (f weekFmt) dist(m float64) string {
	return f.num(m/1000/units.Size(f.system, "dist"), 0) + nbsp + units.Sym(f.system, "dist")
}

func (f weekFmt) temp(c float64) string { return f.num(c, 1) + nbsp + "°C" }
func (f weekFmt) pct(p float64) string  { return f.num(p, 0) + nbsp + "%" }
func (f weekFmt) gb(b uint64) string    { return f.num(float64(b)/(1<<30), 1) + nbsp + "GB" }

// weekday is the short name of the day (Monday = 0 in fmt.weekdays).
func (f weekFmt) weekday(t time.Time) string {
	if i := (int(t.Weekday()) + 6) % 7; i < len(f.days) {
		return f.days[i]
	}
	return ""
}

func (f weekFmt) month(t time.Time) string {
	if i := int(t.Month()) - 1; i < len(f.months) {
		return f.months[i]
	}
	return ""
}

// when is "Tue 24/11 · 14:32" in local time.
func (f weekFmt) when(t time.Time) string {
	t = t.In(f.loc)
	return f.weekday(t) + " " + t.Format(i18n.T(f.lang, "fmt.daymonth")) + " · " + t.Format("15:04")
}

// period is the week from first to last day, e.g. "23–29 November 2026".
func (f weekFmt) period(first, last time.Time) string {
	key := "mail.week.range_month"
	switch {
	case first.Year() != last.Year():
		key = "mail.week.range_years"
	case first.Month() != last.Month():
		key = "mail.week.range_year"
	}
	return i18n.T(f.lang, key, "d1", first.Day(), "m1", f.month(first), "y1", first.Year(),
		"d2", last.Day(), "m2", f.month(last), "y2", last.Year())
}

// duration is "14 min" or "6 h 32 min".
func (f weekFmt) duration(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 60 {
		return i18n.T(f.lang, "mail.week.min", "m", m)
	}
	return i18n.T(f.lang, "mail.week.hm", "h", m/60, "m", m%60)
}

// bars scales the values of the days to at most 110 px; nil values have no bar.
func (f weekFmt) bars(vals [7]*float64, label func(float64) string) []weekBar {
	top := 0.0
	for _, v := range vals {
		if v != nil && *v > top {
			top = *v
		}
	}
	out := make([]weekBar, 7)
	for i, v := range vals {
		out[i].Day = f.days[i%len(f.days)]
		if v == nil {
			out[i].Value = "–"
			continue
		}
		out[i].Value = label(*v)
		if top > 0 {
			out[i].H = int(math.Round(*v / top * 110))
			out[i].Top = *v == top
		}
	}
	return out
}

// weekMessage builds the weekly mail of r: HTML with the icon and the same content as text.
func (e *Engine) weekMessage(lang, system string, r WeekReport) mailer.Message {
	v := e.weekView(lang, system, r)
	var h bytes.Buffer
	if err := weekMailTmpl.Execute(&h, v); err != nil {
		h.Reset() // cannot happen with a parsed template and this view; send the text then
	}
	m := mailer.Message{Subject: v.Title, Text: weekText(v), HTML: h.String()}
	if m.HTML != "" {
		m.Images = []mailer.Image{{CID: mailIconCID, Type: "image/png", Data: MailIcon}}
	}
	return m
}

func (e *Engine) weekView(lang, system string, r WeekReport) weekView {
	loc := r.From.Location()
	f := newWeekFmt(lang, system, loc)
	t := func(key string, args ...interface{}) string { return i18n.T(lang, key, args...) }
	prev := func(s string) string { return t("mail.week.prev", "value", s) }
	last := clock.AddDays(r.To, -1, loc)
	period := f.period(r.From, last)
	date := t("fmt.date")
	v := weekView{
		Lang:   lang,
		Title:  t("mail.week.subject", "period", r.From.Format(date)+" – "+last.Format(date)),
		Head:   t("mail.week.head"),
		Period: period,
		Intro:  t("mail.week.intro"),
		Icon:   template.URL("cid:" + mailIconCID),
	}

	w, p := r.Week, r.Prev
	v.TileRows = [2][2]weekTile{
		{{t("stats.fig.passes"), f.count(w.Passes), prev(f.count(p.Passes))},
			{t("stats.fig.aircraft"), f.count(w.Aircraft), prev(f.count(p.Aircraft))}},
		{{t("stats.fig.missions"), f.count(w.Mil + w.Gov), strings.Join([]string{
			t("mission.mil") + " " + f.count(w.Mil), t("mission.gov") + " " + f.count(w.Gov), prev(f.count(p.Mil + p.Gov))}, " · ")},
			{t("stats.fig.alarms"), f.count(w.Alarms), prev(f.count(p.Alarms))}},
	}

	v.PerDay = t("mail.week.per_day")
	var perDay [7]*float64
	for i, n := range r.PassesPerDay {
		x := float64(n)
		perDay[i] = &x
	}
	v.PassBars = f.bars(perDay, func(x float64) string { return f.num(x, 0) })

	v.ItemsTitle = t("mail.week.items")
	for _, it := range r.Items {
		var what []string
		for _, s := range []string{strings.TrimSpace(it.Callsign), it.Registration, it.TypeCode} {
			if s != "" {
				what = append(what, s)
			}
		}
		if len(what) == 0 {
			what = []string{"–"}
		}
		kind := it.Rule
		if it.Mission() {
			kind = t("mail.week.mission", "name", t(missionKeys[it.Einsatz]))
		}
		v.Items = append(v.Items, weekItem{f.when(it.Time()), strings.Join(what, " · "), kind})
	}
	switch {
	case r.MoreItems > 0:
		v.ItemsEnd = i18n.N(lang, "mail.week.more", r.MoreItems, "n", f.count(r.MoreItems))
	case len(r.Items) == 0:
		v.ItemsEnd = t("mail.week.items_none")
	}

	v.RecTitle = t("mail.week.reception")
	rec := func(label string, now, before *float64, show func(float64) string) {
		if now == nil {
			return
		}
		tile := weekTile{Label: label, Value: show(*now)}
		if before != nil {
			tile.Sub = prev(show(*before))
		}
		v.RecTiles = append(v.RecTiles, tile)
	}
	rec(t("mail.week.range_max"), r.Reception.RangeMax, r.PrevReception.RangeMax, f.dist)
	rec(t("mail.week.range_typ"), r.Reception.RangeTypical, r.PrevReception.RangeTypical, f.dist)
	rec(t("mail.week.msgs"), r.Reception.Msgs, r.PrevReception.Msgs, func(x float64) string { return f.num(x, 0) })

	if a := r.Avail; a.Known {
		v.ReachLabel = t("mail.week.reach")
		digits := 1
		if a.Percent == 100 {
			digits = 0
		}
		v.ReachValue = f.num(a.Percent, digits) + nbsp + "% · "
		if a.Missing == 0 {
			v.ReachValue += t("mail.week.avail_full")
		} else {
			v.ReachValue += t("mail.week.missing", "dur", f.duration(a.Missing))
		}
		v.ReachRed = a.Missing >= weekMaxMissing
	}
	for _, x := range r.RangePerDay {
		if x != nil {
			v.RangeTitle = t("mail.week.range_per_day", "unit", units.Sym(system, "dist"))
			v.RangeBars = f.bars(r.RangePerDay, func(m float64) string {
				return f.num(m/1000/units.Size(system, "dist"), 0)
			})
			break
		}
	}

	v.DevTitle = t("mail.week.devices")
	pi := weekDevice{Title: t("status.pi.title")}
	pi.Rows = f.deviceRows(r.Pi.DeviceWeek)
	if r.Pi.MemMax != nil {
		pi.Rows = append(pi.Rows, weekRow{Label: t("status.pi.mem"), Value: t("mail.week.mem", "max", f.pct(*r.Pi.MemMax))})
	}
	if d := r.Pi.Disk; d.Error == "" && d.TotalBytes > 0 {
		pi.Rows = append(pi.Rows, weekRow{Label: t("status.pi.card"),
			Value: t("mail.week.disk", "free", f.gb(d.FreeBytes), "total", f.gb(d.TotalBytes)),
			Red:   d.Low(false)})
	}
	power := weekRow{Label: t("status.pi.power"), Value: t("mail.week.power_ok")}
	if n := r.Pi.Undervoltage; n > 0 {
		power.Value, power.Red = i18n.N(lang, "mail.week.uv", n, "time", f.when(r.Pi.LastUndervoltage)), true
	}
	pi.Rows = append(pi.Rows, power)
	if b := r.Backup; b.Due {
		row := weekRow{Label: t("mail.week.backup"), Value: t("settings.dbs.due_never")}
		if b.Days >= 0 {
			row.Value = t("settings.dbs.due_days", "n", f.num(float64(b.Days), 0))
		}
		pi.Rows = append(pi.Rows, row)
	}
	v.Devices = append(v.Devices, pi)
	if rows := f.deviceRows(r.Receiver); len(rows) > 0 {
		v.Devices = append(v.Devices, weekDevice{Title: t("mail.week.receiver"), Rows: rows})
	}
	if n := len(v.Devices); n > 0 {
		rows := v.Devices[n-1].Rows
		rows[len(rows)-1].Last = true
	}

	if e.BaseURL != nil {
		if base := e.BaseURL(); base != "" {
			v.URL = template.URL(strings.TrimRight(base, "/") + "/stats.html")
			v.Button = t("mail.week.button")
		}
	}
	version := e.Version
	if version == "" {
		version = "dev"
	}
	v.Footer = []string{
		t("mail.week.footer_sent", "version", version, "time", fmt.Sprintf("%d:00", weekHour)),
		t("mail.week.footer_change"),
		t("mail.week.footer_noreply"),
	}
	return v
}

// deviceRows are temperature and CPU of a device, each only with a value.
func (f weekFmt) deviceRows(d DeviceWeek) []weekRow {
	var rows []weekRow
	if d.TempMax != nil && d.TempAvg != nil {
		rows = append(rows, weekRow{Label: i18n.T(f.lang, "status.pi.temp"),
			Value: i18n.T(f.lang, "mail.week.temp", "max", f.temp(*d.TempMax), "avg", f.temp(*d.TempAvg)),
			Red:   *d.TempMax >= weekHotC})
	}
	if d.CPUAvg != nil && d.CPUMax != nil {
		rows = append(rows, weekRow{Label: i18n.T(f.lang, "status.pi.cpu"),
			Value: i18n.T(f.lang, "mail.week.cpu", "avg", f.pct(*d.CPUAvg), "max", f.pct(*d.CPUMax))})
	}
	return rows
}

// weekText is the plain text alternative of the weekly mail: the same content as lines.
func weekText(v weekView) string {
	var b strings.Builder
	line := func(s ...string) {
		b.WriteString(strings.Join(s, ""))
		b.WriteByte('\n')
	}
	sub := func(s string) string {
		if s == "" {
			return ""
		}
		return " (" + s + ")"
	}
	bars := func(bs []weekBar) string {
		var parts []string
		for _, x := range bs {
			parts = append(parts, x.Day+" "+x.Value)
		}
		return strings.Join(parts, " · ")
	}
	line("ADSBWatch – ", v.Head)
	line(v.Period)
	line(v.Intro)
	line()
	for _, row := range v.TileRows {
		for _, tile := range row {
			line(tile.Label, ": ", tile.Value, sub(tile.Sub))
		}
	}
	line()
	line(v.PerDay, ": ", bars(v.PassBars))
	line()
	line(v.ItemsTitle)
	for _, it := range v.Items {
		line(it.When, "  ", it.What, "  ", it.Kind)
	}
	if v.ItemsEnd != "" {
		line(v.ItemsEnd)
	}
	line()
	line(v.RecTitle)
	for _, tile := range v.RecTiles {
		line(tile.Label, ": ", tile.Value, sub(tile.Sub))
	}
	if v.ReachLabel != "" {
		line(v.ReachLabel, ": ", v.ReachValue)
	}
	if v.RangeBars != nil {
		line(v.RangeTitle, ": ", bars(v.RangeBars))
	}
	line()
	line(v.DevTitle)
	for i, d := range v.Devices {
		if i > 0 {
			line()
		}
		line(d.Title)
		for _, r := range d.Rows {
			line(r.Label, ": ", r.Value)
		}
	}
	if v.URL != "" {
		line()
		line(v.Button, ": ", string(v.URL))
	}
	line()
	line("-- ")
	for _, l := range v.Footer {
		line(l)
	}
	return strings.ReplaceAll(b.String(), nbsp, " ")
}
