package adsb

import "testing"

func TestEmergencyRules(t *testing.T) {
	for s, want := range map[string]bool{"7500": true, "7600": true, "7700": true, "7000": false, "": false} {
		if got := EmergencySquawk(s); got != want {
			t.Errorf("squawk %q: %v, want %v", s, got, want)
		}
	}
	for s, want := range map[string]bool{"general": true, "unlawful": true, "nordo": true, "minfuel": true,
		"downed": true, "none": false, "lifeguard": false, "reserved": false, "": false} {
		if got := EmergencyStatus(s); got != want {
			t.Errorf("status %q: %v, want %v", s, got, want)
		}
	}
}
