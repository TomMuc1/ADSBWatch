package geo

import (
	"math"
	"testing"
)

func near(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v ±%v", name, got, want, tol)
	}
}

func f(v float64) *float64 { return &v }

func TestHaversine(t *testing.T) {
	near(t, "1deg lat", Haversine(50, 8, 51, 8), 111194.93, 0.1)
	near(t, "1deg lon at equator", Haversine(0, 8, 0, 9), 111194.93, 0.1)
	near(t, "same point", Haversine(50, 8, 50, 8), 0, 1e-9)
	// Frankfurt (50.0379,8.5622) -> Berlin BER (52.3667,13.5033): ~430.6 km (independently computed)
	near(t, "FRA-BER", Haversine(50.0379, 8.5622, 52.3667, 13.5033), 430616.04, 0.1)
}

func TestBearing(t *testing.T) {
	near(t, "north", Bearing(50, 8, 51, 8), 0, 1e-6)
	near(t, "east", Bearing(0, 8, 0, 9), 90, 1e-6)
	near(t, "south", Bearing(51, 8, 50, 8), 180, 1e-6)
	near(t, "west", Bearing(0, 9, 0, 8), 270, 1e-6)
}

func TestSlantDistance(t *testing.T) {
	near(t, "3-4-5", SlantDistance(3000, 4000), 5000, 1e-9)
	near(t, "negative height", SlantDistance(3000, -4000), 5000, 1e-9)
}

func TestFlightAltM(t *testing.T) {
	// Baro preferred over GPS: 3000 ft = 914.4 m.
	h, src, ok := FlightAltM(f(3000), f(9999), false)
	near(t, "baro", h, 914.4, 1e-6)
	if src != SourceBaro || !ok {
		t.Errorf("src=%v ok=%v", src, ok)
	}
	// Only GPS altitude available.
	h, src, _ = FlightAltM(nil, f(3000), false)
	near(t, "gps", h, 914.4, 1e-6)
	if src != SourceGPS {
		t.Errorf("src=%v", src)
	}
	// Ground wins, even with altitudes present.
	h, src, ok = FlightAltM(f(3000), f(3000), true)
	if h != 0 || src != SourceGround || !ok {
		t.Errorf("ground: %v %v %v", h, src, ok)
	}
	// Nothing available.
	if _, src, ok = FlightAltM(nil, nil, false); ok || src != SourceNone {
		t.Errorf("none: %v %v", src, ok)
	}
	// Negative altitudes stay negative (no clamping).
	h, _, _ = FlightAltM(f(-100), nil, false)
	near(t, "below", h, -30.48, 1e-9)
}
