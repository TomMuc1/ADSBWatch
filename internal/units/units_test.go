package units

import "testing"

func TestFormat(t *testing.T) {
	for _, c := range []struct {
		kind, dec, want string
		v               float64
	}{
		{"dist", ",", "2,3 km", 2.34},
		{"dist", ".", "2.3 km", 2.34},
		{"alt", ",", "850 m", 850.2},
		{"speed", ".", "463 km/h", 463},
		{"vrate", ",", "4,5 m/s", 4.5},
		{"alt", ",", "11 887 m", 11887},
		{"alt", ",", "-1 000 m", -1000},
		{"vrate", ",", "0,0 m/s", -0.04},
	} {
		if got := Format(Metric, c.kind, c.v, c.dec, " "); got != c.want {
			t.Errorf("%s %v: %q, want %q", c.kind, c.v, got, c.want)
		}
	}
}

func TestFormatSystems(t *testing.T) {
	for _, c := range []struct {
		system, kind, want string
		v                  float64
	}{
		{Imperial, "dist", "1.9 mi", 3},
		{Aviation, "dist", "1.6 NM", 3},
		{Imperial, "alt", "6,562 ft", 2000},
		{Aviation, "alt", "6,562 ft", 2000},
		{Imperial, "speed", "497 mph", 800},
		{Aviation, "speed", "432 kt", 800},
		{Imperial, "vrate", "984 ft/min", 5},
		{Aviation, "vrate", "984 ft/min", 5},
		{"", "dist", "3.0 km", 3},
	} {
		if got := Format(c.system, c.kind, c.v, ".", ","); got != c.want {
			t.Errorf("%s %s %v: %q, want %q", c.system, c.kind, c.v, got, c.want)
		}
	}
}
