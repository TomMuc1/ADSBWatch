package web

import (
	"os"
	"strings"
	"testing"

	"adsbwatch/internal/config"
)

// The "Default" button of the settings takes its values from extlinks.js; they
// must be the ones of the service.
func TestExtLinkDefaults(t *testing.T) {
	b, err := os.ReadFile("static/extlinks.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{config.DefaultLinkCall, config.DefaultLinkReg, config.DefaultLinkHex} {
		if !strings.Contains(string(b), `"`+want+`"`) {
			t.Errorf("extlinks.js lacks %s", want)
		}
	}
}
