package alarm

import (
	"testing"
	"time"

	"adsbwatch/internal/einsatz"
)

func TestEinsatzMatches(t *testing.T) {
	codes := []string{einsatz.Mil, einsatz.MilMaybe, einsatz.Gov, einsatz.GovMaybe, ""}
	for filter, want := range map[string][]bool{
		"":    {true, true, true, true, true},
		"mil": {true, true, false, false, false},
		"gov": {false, false, true, true, false},
		"any": {true, true, true, true, false},
	} {
		for i, c := range codes {
			if got := einsatzMatches(filter, c); got != want[i] {
				t.Errorf("filter %q, code %q: %v", filter, c, got)
			}
		}
	}
}

// An aircraft that is only identified while already inside the zone still alerts, and a
// classification that comes and goes does not alert again.
func TestEinsatzRuleLateLookup(t *testing.T) {
	ru := rule("Mil")
	ru.Einsatz, ru.LockoutMin = "mil", 0
	r := newRig(t, ru)
	flags := ""
	r.e.Lookup = func(string) (string, string, string, string) { return "", "", "", flags }
	step := func() {
		r.now = r.now.Add(time.Second)
		r.tick(r.plane("aaaaaa", 0.01, 500))
	}
	step()
	if r.count() != 0 {
		t.Fatalf("unclassified aircraft mailed: %v", r.mails)
	}
	flags = "10"
	step()
	flags = ""
	step()
	flags = "10"
	step()
	if r.count() != 1 {
		t.Fatalf("expected one mail, got %v", r.mails)
	}
}
