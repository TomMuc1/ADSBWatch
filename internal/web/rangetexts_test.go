package web

import (
	"regexp"
	"strings"
	"testing"

	"adsbwatch/internal/i18n"
)

// The pages build the label of each time range button as "reception.range.<name>" at run
// time, so a missing text shows up only in the browser. Every name of a RANGES list must
// have its text in every selectable language.
func TestRangeButtonTexts(t *testing.T) {
	list := regexp.MustCompile(`RANGES = \[([^\]]*)\]`)
	for _, page := range []string{"static/stats.html", "static/reception.html", "static/pi.js"} {
		src, err := staticFS.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		m := list.FindSubmatch(src)
		if m == nil {
			t.Fatalf("%s: no RANGES list", page)
		}
		for _, name := range strings.Split(string(m[1]), ",") {
			key := "reception.range." + strings.Trim(strings.TrimSpace(name), `"`)
			for _, lang := range i18n.Langs {
				if i18n.Table(lang)[key] == "" {
					t.Errorf("%s: %s has no text in %s", page, key, lang)
				}
			}
		}
	}
}
