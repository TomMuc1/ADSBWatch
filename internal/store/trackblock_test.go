package store

import (
	"encoding/json"
	"errors"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"adsbwatch/internal/geo"
	"adsbwatch/internal/pack"
)

const tbLat, tbLon = 50.0, 8.0

// checkTrack packs p in both forms, reads it back, compares and returns the plain block.
func checkTrack(t *testing.T, name string, p []Position, lat, lon float64) []byte {
	t.Helper()
	b := encodeTrack(p, lat, lon, false)
	for _, b := range [][]byte{b, encodeTrack(p, lat, lon, true)} {
		got, err := decodeTrack(b)
		if err != nil {
			t.Fatalf("%s, version %d: %v", name, b[0], err)
		}
		if len(got) != len(p) {
			t.Fatalf("%s, version %d: %d positions, want %d", name, b[0], len(got), len(p))
		}
		for i := range p {
			if !samePosition(p[i], got[i]) {
				t.Fatalf("%s, version %d: position %d = %+v, want %+v", name, b[0], i, got[i], p[i])
			}
		}
	}
	return b
}

// randomTrack invents a flight as the receiver delivers it, seen from tbLat, tbLon.
func randomTrack(rnd *rand.Rand, n int) []Position {
	p := make([]Position, n)
	ts, lat, lon, alt := int64(1766000000000)+rnd.Int63n(1e9), 49.5+rnd.Float64(), 7.5+rnd.Float64(), int64(rnd.Intn(1600))*25
	dlat, dlon := rnd.Float64()*0.002-0.001, rnd.Float64()*0.002-0.001
	grid := func(v, g float64) *float64 { v = math.Round(v*g) / g; return &v }
	for i := range p {
		x := &p[i]
		ts += 500 + rnd.Int63n(15000)
		lat, lon = lat+dlat, lon+dlon
		alt += int64(rnd.Intn(5)-2) * 25
		x.TS, x.Lat, x.Lon = ts, *grid(lat, 1e6), *grid(lon, 1e6)
		x.Src, x.HeightSrc = "adsb", "baro"
		if rnd.Intn(5) == 0 {
			x.Src = "mlat"
		}
		a, g, v := alt, alt+int64(rnd.Intn(9))*25, int64(rnd.Intn(41)-20)*64
		switch rnd.Intn(8) {
		case 0:
			x.HeightSrc, x.AltGeomFt = "gps", &g
		case 1:
			x.HeightSrc = "ground"
		case 2:
			x.HeightSrc = ""
		default:
			x.AltBaroFt, x.AltGeomFt = &a, &g
		}
		if rnd.Intn(4) > 0 {
			x.GSKt, x.Track, x.VRateFpm = grid(rnd.Float64()*500, 10), grid(rnd.Float64()*360, 10), &v
			x.RSSI, x.Squawk = grid(-rnd.Float64()*40, 10), "1000"
		}
		derive(x)
	}
	return p
}

// derive fills height and distance as the service computes them.
func derive(x *Position) {
	x.HeightM = trackHeight(x)
	d := geo.Haversine(tbLat, tbLon, x.Lat, x.Lon)
	x.DistM = &d
}

func TestTrackBlock(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewSource(1))
	base := func() []Position { return randomTrack(rnd, 200) }
	f := func(v float64) *float64 { return &v }
	n := func(v int64) *int64 { return &v }

	checkTrack(t, "no position", nil, tbLat, tbLon)
	checkTrack(t, "one position", randomTrack(rnd, 1), tbLat, tbLon)
	p := base()
	plain := len(checkTrack(t, "usual", p, tbLat, tbLon))

	// Whatever is empty stays empty.
	checkTrack(t, "all empty", []Position{{TS: 5}, {TS: 6}, {TS: 7}}, tbLat, tbLon)

	// Values off their grid.
	for name, change := range map[string]func(x *Position){
		"latitude":      func(x *Position) { x.Lat = 50.12345678 },
		"longitude":     func(x *Position) { x.Lon = math.Nextafter(x.Lon, 9) },
		"baro":          func(x *Position) { x.AltBaroFt = n(1013) },
		"geom":          func(x *Position) { x.AltGeomFt = n(-7) },
		"speed":         func(x *Position) { x.GSKt = f(123.456789) },
		"track 0.01":    func(x *Position) { x.Track = f(123.45) },
		"track":         func(x *Position) { x.Track = f(math.Pi) },
		"vertical rate": func(x *Position) { x.VRateFpm = n(65) },
		"signal":        func(x *Position) { x.RSSI = f(-0.30000000000000004) },
		"minus zero":    func(x *Position) { x.RSSI = f(math.Copysign(0, -1)) },
		"infinite":      func(x *Position) { x.GSKt = f(math.Inf(1)) },
		"huge altitude": func(x *Position) { x.AltBaroFt, x.AltGeomFt = n(math.MinInt64), n(math.MaxInt64) },
		"text":          func(x *Position) { x.Squawk, x.Src, x.HeightSrc = "ä 7700", "other", "?" },
	} {
		p := base()
		change(&p[77])
		derive(&p[77])
		checkTrack(t, name, p, tbLat, tbLon)
	}

	// Height or distance that do not follow from the rest.
	p = base()
	p[3].HeightM = f(math.Nextafter(1234.5, 0))
	p[4].HeightM = nil
	checkTrack(t, "own height", p, tbLat, tbLon)
	p = base()
	p[3].DistM = nil
	checkTrack(t, "no distance", p, tbLat, tbLon)

	// Times that stand still, run back or have a pause.
	p = base()
	p[10].TS, p[20].TS, p[30].TS = p[9].TS, p[19].TS-1000, p[29].TS+36e5
	checkTrack(t, "times", p, tbLat, tbLon)

	// The house was moved: the stored distances stay exact, bit for bit.
	p = base()
	got, err := decodeTrack(encodeTrack(p, tbLat+0.01, tbLon, false))
	if err != nil {
		t.Fatal(err)
	}
	for i := range p {
		if !samePosition(p[i], got[i]) || !sameFloat(p[i].DistM, got[i].DistM) {
			t.Fatalf("house moved: position %d = %+v, want %+v", i, got[i], p[i])
		}
	}
	if moved := len(encodeTrack(p, tbLat+0.01, tbLon, false)); moved < plain+len(p)*4 {
		t.Errorf("house moved: %d bytes, usual %d: the distances are not in the block", moved, plain)
	}

	for i := 0; i < 500; i++ {
		checkTrack(t, "random", randomTrack(rnd, 1+rnd.Intn(300)), tbLat, tbLon)
	}
}

func TestTrackBlockDamaged(t *testing.T) {
	b := encodeTrack(randomTrack(rand.New(rand.NewSource(2)), 50), tbLat, tbLon, false)
	for i := range b {
		c := append([]byte(nil), b...)
		c[i] ^= 1
		if _, err := decodeTrack(c); err == nil {
			t.Fatalf("byte %d changed: no error", i)
		}
	}
	if _, err := decodeTrack(nil); !errors.Is(err, pack.ErrDamaged) {
		t.Errorf("empty block: %v", err)
	}
	_, raw, err := pack.Open(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeTrack(pack.Seal(trackDense+1, raw)); err == nil || errors.Is(err, pack.ErrDamaged) {
		t.Errorf("newer version: %v, want an error that names it", err)
	}
	// Right checksum, wrong content.
	for i := 0; i < len(raw); i++ {
		if _, err := decodeTrack(pack.Seal(trackVersion, raw[:i])); !errors.Is(err, pack.ErrDamaged) {
			t.Fatalf("content cut to %d bytes: %v", i, err)
		}
		c := append([]byte(nil), raw...)
		c[i] ^= 0xff
		decodeTrack(pack.Seal(trackVersion, c)) // any result, but no panic
	}
}

// TestTrackBlockReal packs all tracks of a real database and compares them with the
// original: ADSB_TRACKCHECK_DB=<copy of adsbwatch.db>, with its config.json beside it (house).
func TestTrackBlockReal(t *testing.T) {
	path := os.Getenv("ADSB_TRACKCHECK_DB")
	if path == "" {
		t.Skip("ADSB_TRACKCHECK_DB not set")
	}
	var cfg struct{ House struct{ Lat, Lon float64 } }
	j, err := os.ReadFile(filepath.Join(filepath.Dir(path), "config.json"))
	if err == nil {
		err = json.Unmarshal(j, &cfg)
	}
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var want int
	if err := d.SQL.QueryRow(`SELECT count(*) FROM positions`).Scan(&want); err != nil {
		t.Fatal(err)
	}
	rows, err := d.SQL.Query(`SELECT id FROM passes ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	var n, bad, size, tracks, computed int
	var maxDiff float64
	for _, id := range ids {
		p, err := d.PassTrack(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(p) == 0 {
			continue
		}
		b := encodeTrack(p, cfg.House.Lat, cfg.House.Lon, false)
		got, err := decodeTrack(b)
		if err != nil || len(got) != len(p) {
			t.Fatalf("pass %d: %d of %d positions, %v", id, len(got), len(p), err)
		}
		exact := true
		for i := range p {
			if !samePosition(p[i], got[i]) {
				bad++
			}
			if p[i].DistM != nil && got[i].DistM != nil {
				diff := math.Abs(*p[i].DistM - *got[i].DistM)
				maxDiff = math.Max(maxDiff, diff)
				exact = exact && diff == 0
			}
		}
		if !exact {
			computed++
		}
		n, size, tracks = n+len(p), size+len(b), tracks+1
	}
	t.Logf("%d tracks, %d of %d positions, different: %d, %.2f bytes per position; distance off by at most %.1e m (in %d tracks)",
		tracks, n, want, bad, float64(size)/float64(n), maxDiff, computed)
	if bad > 0 || n != want {
		t.Error("the tracks are not the same")
	}
}
