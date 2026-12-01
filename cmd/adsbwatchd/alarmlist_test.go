package main

import (
	"testing"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/alarm"
)

func TestCompleteAlarm(t *testing.T) {
	peek := func(hex string) acdb.Info {
		if hex == "abc123" {
			return acdb.Info{Registration: "D-EABC"}
		}
		return acdb.Info{}
	}
	for _, c := range []struct {
		in             alarm.Entry
		callsign, regs string
	}{
		{alarm.Entry{Hex: "abc123", Aircraft: "DLH1"}, "DLH1", "D-EABC"},
		{alarm.Entry{Hex: "abc123", Aircraft: "ABC123"}, "", "D-EABC"},
		{alarm.Entry{Hex: "abc123", Aircraft: "DLH1", Callsign: "OWN1", Registration: "D-EOWN"}, "OWN1", "D-EOWN"},
		{alarm.Entry{Rule: alarm.RuleSystem, Aircraft: "-"}, "", ""},
	} {
		e := c.in
		completeAlarm(&e, peek)
		if e.Callsign != c.callsign || e.Registration != c.regs {
			t.Errorf("%+v: callsign %q, registration %q", c.in, e.Callsign, e.Registration)
		}
	}
}
