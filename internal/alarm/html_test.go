package alarm

// The HTML version of the alarm mail (SPEC 7).

import (
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/units"
)

func TestHTMLSameValuesAsText(t *testing.T) {
	links := config.DefaultDisplay().Links
	i := full()
	i.Operator, i.Einsatz = "Lufthansa", "mil?"
	for _, lang := range i18n.Langs {
		page := html.UnescapeString(HTML(lang, units.Metric, i, links))
		rows := mailRows(lang, units.Metric, i, links)
		if len(rows) < 14 {
			t.Fatalf("%s: %d rows", lang, len(rows))
		}
		text := Body(lang, units.Metric, i)
		for _, r := range rows {
			if !strings.Contains(text, r.Label+": "+r.Value+"\n") {
				t.Errorf("%s: text lacks %q", lang, r.Label)
			}
			if !strings.Contains(page, ">"+r.Label+":</td>") || !strings.Contains(page, ">"+r.Value+"<") {
				t.Errorf("%s: HTML lacks %q %q", lang, r.Label, r.Value)
			}
		}
		if !strings.Contains(page, `<a href="http://192.168.1.10:8090/detail.html?hex=3c6444&ts=1795433405000">`) {
			t.Errorf("%s: no details link:\n%s", lang, page)
		}
	}
}

func TestHTMLLinks(t *testing.T) {
	links := config.DefaultDisplay().Links
	const call = `<a href="https://www.flightradar24.com/DLH123">DLH123</a>`
	const reg = `<a href="https://flightaware.com/live/flight/D-AIXA">D-AIXA</a>`
	const hex = `<a href="https://globe.adsbexchange.com/?icao=3c6444">3C6444</a>`
	has := func(i Info, l config.Links) string { return HTML("en", units.Metric, i, l) }
	for _, want := range []string{call, reg, hex} {
		if !strings.Contains(has(full(), links), want) {
			t.Errorf("lacks %s", want)
		}
	}
	// only the details page remains without templates
	if p := has(full(), config.Links{}); strings.Count(p, "<a ") != 1 {
		t.Errorf("empty templates:\n%s", p)
	}
	i := full()
	i.Hex = "~3c6444"
	if p := has(i, links); strings.Contains(p, "adsbexchange") || !strings.Contains(p, call) {
		t.Errorf("~ hex:\n%s", p)
	}
	i = full()
	i.Reg = ""
	// a template that would work without the value must not turn "unknown" into a link
	p := has(i, config.Links{Reg: "https://example.com/{hex}"})
	if strings.Count(p, "<a ") != 1 || !strings.Contains(p, ">unknown</td>") {
		t.Errorf("without registration:\n%s", p)
	}
	if p := has(full(), config.Links{Call: "javascript:alert({call})"}); strings.Contains(p, "javascript:") {
		t.Errorf("script:\n%s", p)
	}
	i = full()
	i.RuleName = "<b>x</b>"
	if p := has(i, links); strings.Contains(p, "<b>") || !strings.Contains(p, "&lt;b&gt;x") {
		t.Errorf("not escaped:\n%s", p)
	}
}

// Writes the mail of every language when ADSBWATCH_ALARMMAIL_OUT names a folder.
func TestAlarmMailSamples(t *testing.T) {
	dir := os.Getenv("ADSBWATCH_ALARMMAIL_OUT")
	if dir == "" {
		t.Skip("ADSBWATCH_ALARMMAIL_OUT not set")
	}
	i := full()
	i.Operator, i.Einsatz = "Lufthansa", "mil?"
	for _, lang := range i18n.Langs {
		files := map[string]string{
			"alarmmail-" + lang + ".html": HTML(lang, units.Metric, i, config.DefaultDisplay().Links),
			"alarmmail-" + lang + ".txt":  Subject(lang, units.Metric, i) + "\n\n" + Body(lang, units.Metric, i),
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
