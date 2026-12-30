package einsatz

import "testing"

func TestClassify(t *testing.T) {
	cases := []struct {
		name      string
		in        Input
		code, why string
	}{
		{"empty", Input{}, "", ""},
		{"airliner", Input{Hex: "3C6444", Callsign: "DLH4AB", Category: "A3", Operator: "Lufthansa"}, "", ""},
		{"flag mil", Input{Flags: "10"}, Mil, "piaware_mil"},
		{"flag mil from the list", Input{Flags: "2"}, Mil, "list_mil"},
		{"interesting from the list", Input{Flags: "02"}, GovMaybe, "list_interesting"},
		{"german mil registration", Input{Registration: "54+01"}, Mil, "registration"},
		{"mil callsign", Input{Callsign: "gaf123 "}, Mil, "callsign:GAF"},
		{"mil operator", Input{Operator: "German Air Force"}, Mil, "operator"},
		{"gov callsign rescue", Input{Callsign: "CHX17"}, Gov, "callsign:CHX"},
		{"gov callsign longest prefix", Input{Callsign: "EDELWEISS1"}, Gov, "callsign:EDELWEISS"},
		{"gov operator", Input{Operator: "Bundespolizei-Fliegerstaffel"}, Gov, "operator"},
		{"mil? hex block", Input{Hex: "3EA123"}, MilMaybe, "hexblock:DE"},
		{"mil? hex block US", Input{Hex: "ae1234"}, MilMaybe, "hexblock:US"},
		{"non-icao hex ignored", Input{Hex: "~3ea123"}, "", ""},
		{"gov? flag interesting", Input{Flags: "01"}, GovMaybe, "piaware_interesting"},
		{"gov? squawk", Input{Squawks: []string{"1000", "0020"}}, GovMaybe, "squawk_0020"},
		{"gov? helicopter", Input{Category: "A7"}, GovMaybe, "helicopter"},
		{"gov? police squadron", Input{Callsign: "HUMMEL1"}, GovMaybe, "callsign:HUMMEL"},
		{"bad hex ignored", Input{Hex: "zz"}, "", ""},
		// priority: mil > gov > mil? > gov?, reasons of all hits collected
		{"mil beats gov", Input{Callsign: "GAF1", Operator: "Polizei"}, Mil, "callsign:GAF, operator"},
		{"gov beats mil?", Input{Callsign: "CHX5", Hex: "3EA000"}, Gov, "callsign:CHX, hexblock:DE"},
		{"mil? beats gov?", Input{Hex: "3EBFFF", Category: "A7"}, MilMaybe, "hexblock:DE, helicopter"},
		{"all reasons", Input{Flags: "11", Hex: "3F4000", Squawks: []string{"0020"}}, Mil,
			"piaware_mil, hexblock:DE, piaware_interesting, squawk_0020"},
	}
	for _, c := range cases {
		code, why := Classify(c.in)
		if code != c.code || why != c.why {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, code, why, c.code, c.why)
		}
	}
}

func TestHexBlockEdges(t *testing.T) {
	if hexBlock("3E9FFF") != "" || hexBlock("3EC000") != "" {
		t.Error("hex just outside DE block must not match")
	}
	if hexBlock("3EA000") != "DE" || hexBlock("3EBFFF") != "DE" {
		t.Error("hex block edges must match")
	}
}
