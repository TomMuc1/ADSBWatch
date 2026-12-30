package selection

import (
	"testing"

	"adsbwatch/internal/einsatz"
)

func TestValid(t *testing.T) {
	for _, e := range []string{"DLH*", "d-hdsi", "54+01", "3c6444", "*A7", "1234567890123456", "A"} {
		if !Valid(e) {
			t.Errorf("%q refused", e)
		}
	}
	for _, e := range []string{"", "*", "-", "**+-", "12345678901234567", "A B", "D_X", "ä", "a,b", "~3c6444"} {
		if Valid(e) {
			t.Errorf("%q accepted", e)
		}
	}
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		entry string
		want  bool
	}{
		// the aircraft: 3c6444, DLH4AB, D-HDSI, EC35
		{"3C6444", true}, {"3c6444", true}, {"3c64*", true}, {"3c6445", false},
		{"dlh*", true}, {"DLH", false}, {"DLH4AB", true}, {"*4AB", true}, {"D*4*B", true}, {"D*4*C", false},
		{"D-HDSI", true}, {"DHDSI", true}, {"dhd*", true}, {"D-H*", true}, {"DH-DSI", true}, {"HDSI", false},
		{"EC35", true}, {"EC*", true}, {"EC3", false},
		{"DLH4AB*", true}, {"*DLH4AB", true}, {"DLH4AB*B", false}, {"D*LH*LH*", false},
	} {
		if got := Match([]string{"NOPE1", c.entry}, "3c6444", "DLH4AB", "D-HDSI", "EC35"); got != c.want {
			t.Errorf("%q: %v", c.entry, got)
		}
	}
	if !Match([]string{"54+01"}, "", "", "54+01", "") {
		t.Error("54+01")
	}
	// a hyphen counts everywhere but in the registration
	if Match([]string{"DL-H1"}, "", "DLH1", "", "") {
		t.Error("hyphen ignored in the callsign")
	}
	// what is not known never fits
	if Match([]string{"A*", "*A", "*A*"}, "", " ", "", "") || Match(nil, "3c6444", "", "", "") {
		t.Error("unknown values fit")
	}
}

func TestSelects(t *testing.T) {
	ac := func(in einsatz.Input) Aircraft { return Aircraft{Input: in} }
	mil := ac(einsatz.Input{Callsign: "GAF123"})
	maybeMil := ac(einsatz.Input{Hex: "3ea001"})
	gov := ac(einsatz.Input{Callsign: "CHX16"})
	maybeGov := ac(einsatz.Input{Callsign: "IBIS1"})
	heli := ac(einsatz.Input{Category: "A7"})
	heliType := Aircraft{ICAODesc: "H2T"}
	emergency := Aircraft{Emergency: true}
	plain := Aircraft{Input: einsatz.Input{Callsign: "DLH1", Category: "A3"}, Type: "A320", ICAODesc: "L2J"}
	for name, c := range map[string]struct {
		s       Selection
		yes, no []Aircraft
	}{
		"nothing chosen": {Selection{Only: []string{}}, []Aircraft{mil, plain, {}}, nil},
		"military":       {Selection{Mil: true}, []Aircraft{mil, maybeMil}, []Aircraft{gov, maybeGov, plain, emergency}},
		"authority":      {Selection{Gov: true}, []Aircraft{gov, maybeGov, heli}, []Aircraft{mil, maybeMil, plain}},
		"helicopter":     {Selection{Heli: true}, []Aircraft{heli, heliType}, []Aircraft{mil, plain}},
		"emergency":      {Selection{Emergency: true}, []Aircraft{emergency}, []Aircraft{mil, heli, plain}},
		"entries":        {Selection{Only: []string{"A320"}}, []Aircraft{plain}, []Aircraft{mil, heli, {}}},
		"any one is enough": {Selection{Only: []string{"A320"}, Mil: true, Heli: true},
			[]Aircraft{plain, mil, heliType}, []Aircraft{maybeGov, emergency}},
	} {
		for _, a := range c.yes {
			if !c.s.Selects(a) {
				t.Errorf("%s: not selected: %+v", name, a)
			}
		}
		for _, a := range c.no {
			if c.s.Selects(a) {
				t.Errorf("%s: selected: %+v", name, a)
			}
		}
	}
}
