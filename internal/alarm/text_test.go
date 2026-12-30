package alarm

import (
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/units"
)

func fp(v float64) *float64 { return &v }

var testZone, _ = time.LoadLocation("Europe/Berlin")

func TestCompass(t *testing.T) {
	cases := map[float64]string{0: "N", 359: "N", 45: "NO", 90: "O", 180: "S", 225: "SW", 315: "NW", 337.5: "NNW", -90: "W", 11.24: "N", 11.25: "NNO"}
	for deg, want := range cases {
		if got := Compass("de", deg); got != want {
			t.Errorf("Compass(%v) = %s, want %s", deg, got, want)
		}
	}
}

func full() Info {
	return Info{
		RuleName: "Tiefflug", Time: time.Date(2026, 11, 23, 11, 30, 5, 0, time.UTC).In(testZone),
		Callsign: "DLH123", Hex: "3c6444", Reg: "D-AIXA", Type: "A359",
		HeightM: fp(850), AltFt: fp(3500), DistKm: fp(2.34), Bearing: fp(315),
		SpeedKmh: fp(463), ClimbMs: fp(-4.5), Squawk: "1234",
		BaseURL: "http://192.168.1.10:8090/",
	}
}

func TestSubject(t *testing.T) {
	if got, want := Subject("de", units.Metric, full()), "ADS-B Alarm: DLH123 / D-AIXA – 850 m, 2,3 km"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	i := full()
	i.Callsign, i.Reg = "", ""
	if !strings.Contains(Subject("de", units.Metric, i), "3C6444") {
		t.Error("hex fallback missing")
	}
	if got := Subject("de", units.Metric, Info{Hex: "abc123"}); got != "ADS-B Alarm: ABC123 – ? m, ? km" {
		t.Errorf("unknown values: %q", got)
	}
}

func TestBodyFull(t *testing.T) {
	b := Body("de", units.Metric, full())
	for _, want := range []string{
		"Regel: Tiefflug",
		"12:30:05 CET", // testZone in November
		"Rufzeichen: DLH123",
		"Hex: 3C6444",
		"Kennzeichen: D-AIXA",
		"Typ: A359",
		"Flughöhe: 850 m (3.500 ft, FL035)",
		"2,3 km",
		"NW (315°) vom Standort",
		"463 km/h (250 kt)",
		"Sinken 4,5 m/s",
		"Squawk: 1234",
		"http://192.168.1.10:8090/detail.html?hex=3c6444&ts=1795433405000",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(b, "openstreetmap") {
		t.Errorf("body must not contain a map link:\n%s", b)
	}
	t.Log("\n" + b)
}

func TestBodyMinimal(t *testing.T) {
	b := Body("de", units.Metric, Info{RuleName: "R", Time: time.Now(), Hex: "abc123"})
	if !strings.Contains(b, "unbekannt") || strings.Contains(b, "openstreetmap") || strings.Contains(b, "Detailseite") {
		t.Errorf("minimal body:\n%s", b)
	}
}

func TestBodyEnglishImperial(t *testing.T) {
	if got, want := Subject("en", units.Imperial, full()), "ADS-B alert: DLH123 / D-AIXA – 2,789 ft, 1.5 mi"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	b := Body("en", units.Imperial, full())
	for _, want := range []string{
		"Rule: Tiefflug",
		"23/11/2026 12:30:05 CET",
		"Altitude: 2,789 ft (FL035)",
		"1.5 mi",
		"NW (315°) from the location",
		"288 mph (250 kt)",
		"Descending 886 ft/min",
		"Details page: http://192.168.1.10:8090/detail.html?hex=3c6444",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
}

// Aviation units are not repeated in brackets; below 1000 ft there is no flight level.
func TestBodyAviation(t *testing.T) {
	b := Body("en", units.Aviation, full())
	for _, want := range []string{"2,789 ft (FL035)\n", "1.3 NM", " 250 kt\n", "Descending 886 ft/min"} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
	i := full()
	i.HeightM, i.AltFt = fp(150), fp(500)
	if b := Body("en", units.Aviation, i); !strings.Contains(b, "492 ft\n") {
		t.Errorf("low altitude:\n%s", b)
	}
}

// TestBodyLanguages prints the mail of every language (go test -run TestBody -v) and checks
// that each has 16 compass names.
func TestBodyLanguages(t *testing.T) {
	for _, lang := range i18n.Langs {
		if n := len(strings.Fields(i18n.T(lang, "mail.compass"))); n != 16 {
			t.Fatalf("%s: %d compass names", lang, n)
		}
		for _, system := range []string{units.Metric, units.Imperial} {
			t.Logf("[%s %s] %s\n%s", lang, system, Subject(lang, system, full()), Body(lang, system, full()))
		}
	}
}

// Just west of north is 0 degrees, not 360.
func TestBearingNorth(t *testing.T) {
	for b, want := range map[float64]string{359.6: "N (0°)", 359.4: "N (359°)", 0.4: "N (0°)"} {
		i := full()
		i.Bearing = fp(b)
		if body := Body("de", units.Metric, i); !strings.Contains(body, want) {
			t.Errorf("%v: no %q in\n%s", b, want, body)
		}
	}
}
