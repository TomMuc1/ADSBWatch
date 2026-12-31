package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// The manual explains every field and button of the settings page (SPEC 9): each is
// named by a data-field attribute in manual.html. It names none that does not exist.
func TestManualCoversSettings(t *testing.T) {
	read := func(name string) string {
		b, err := fs.ReadFile(staticFS, "static/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	manual, page := read("manual.html"), read("settings.html")

	documented := map[string]bool{}
	for _, m := range regexp.MustCompile(`data-field="([^"]+)"`).FindAllStringSubmatch(manual, -1) {
		for _, f := range strings.Fields(m[1]) {
			documented[f] = true
		}
	}

	var want []string
	form := page[strings.Index(page, `<form id="f"`):] // the lock window has a form of its own
	form = form[:strings.Index(form, `</form>`)]
	// Controls with an id. "reload" is the "Reset" button next to "Save", explained in the text.
	for _, tag := range regexp.MustCompile(`<(?:input|select|textarea|button|a)\b[^>]*>`).FindAllString(form, -1) {
		if m := regexp.MustCompile(`\sid="([^"]+)"`).FindStringSubmatch(tag); m != nil && m[1] != "reload" {
			want = append(want, m[1])
		}
	}
	// The fields of an alert rule are built by the script.
	list := page[strings.Index(page, "var RULE_FIELDS"):]
	list = list[:strings.Index(list, "];")]
	for _, m := range regexp.MustCompile(`\["([a-z_]+)", t\(`).FindAllStringSubmatch(list, -1) {
		want = append(want, "rule."+m[1])
	}
	// Those of a target of the receiver, too.
	start, end := strings.Index(page, "function pushEl"), strings.Index(page, "// The steps of the receiver")
	field := regexp.MustCompile(`data-f="([a-z_]+)"`)
	for _, m := range field.FindAllStringSubmatch(page[start:end], -1) {
		want = append(want, "push."+m[1])
	}
	for _, m := range field.FindAllStringSubmatch(page[:start]+page[end:], -1) {
		want = append(want, "rule."+m[1])
	}

	if len(want) < 40 {
		t.Fatalf("only %d fields found on the settings page", len(want))
	}
	real := map[string]bool{"rule.delete": true, "push.delete": true} // buttons the script builds without a name
	for _, f := range want {
		if !documented[f] {
			t.Errorf("manual.html does not explain %q", f)
		}
		real[f] = true
	}
	for f := range documented {
		if real[f] {
			continue
		}
		t.Errorf("manual.html explains %q, which the settings page does not have", f)
	}
}
