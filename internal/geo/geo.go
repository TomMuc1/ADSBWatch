// Package geo holds the distance and height formulas (SPEC 5).
package geo

import "math"

const (
	EarthRadiusM = 6371000.0
	FeetToM      = 0.3048
)

// HeightSource tells which altitude a height was derived from.
type HeightSource string

const (
	SourceNone   HeightSource = ""
	SourceGPS    HeightSource = "gps"
	SourceBaro   HeightSource = "baro"
	SourceGround HeightSource = "ground"
)

func rad(d float64) float64 { return d * math.Pi / 180 }

// Haversine returns the horizontal distance in metres between two points.
func Haversine(lat1, lon1, lat2, lon2 float64) float64 {
	p1, p2 := rad(lat1), rad(lat2)
	dp, dl := p2-p1, rad(lon2-lon1)
	a := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * EarthRadiusM * math.Asin(math.Min(1, math.Sqrt(a)))
}

// Bearing returns the initial bearing in degrees (0..360, 0 = north) from point 1 to point 2.
func Bearing(lat1, lon1, lat2, lon2 float64) float64 {
	p1, p2, dl := rad(lat1), rad(lat2), rad(lon2-lon1)
	y := math.Sin(dl) * math.Cos(p2)
	x := math.Cos(p1)*math.Sin(p2) - math.Sin(p1)*math.Cos(p2)*math.Cos(dl)
	b := math.Atan2(y, x) * 180 / math.Pi
	return math.Mod(b+360, 360)
}

// SlantDistance combines horizontal distance and height difference (both m).
func SlantDistance(horizontalM, heightM float64) float64 {
	return math.Hypot(horizontalM, heightM)
}

// FlightAltM returns the flight altitude in metres as sent by the transponder
// (SPEC 5, K6): alt_baro first, then alt_geom; ground = 0 m. Altitudes are in ft.
// ok is false when no altitude is available.
func FlightAltM(altBaroFt, altGeomFt *float64, ground bool) (m float64, src HeightSource, ok bool) {
	switch {
	case ground:
		return 0, SourceGround, true
	case altBaroFt != nil:
		return *altBaroFt * FeetToM, SourceBaro, true
	case altGeomFt != nil:
		return *altGeomFt * FeetToM, SourceGPS, true
	}
	return 0, SourceNone, false
}
