package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/pack"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/zone"
)

// checkDense is checkTrack for a track that must take the dense form; it returns the dense block.
func checkDense(t *testing.T, name string, p []Position) []byte {
	t.Helper()
	checkTrack(t, name, p, tbLat, tbLon)
	b := encodeTrack(p, tbLat, tbLon, true)
	if b[0] != trackDense {
		t.Fatalf("%s: does not fit the dense form", name)
	}
	return b
}

// cprTrack invents a flight as an aircraft sends it: positions on the CPR grid, speed and heading
// from whole knots.
func cprTrack(rnd *rand.Rand, n int, lat, lon float64) []Position {
	p := make([]Position, n)
	m := trackModel{track: 10}
	ts, alt, vr := int64(1766000000000)+rnd.Int63n(1e9), int64(rnd.Intn(1600))*25, int64(rnd.Intn(41)-20)*64
	kx, ky := int64(rnd.Intn(900)-450), int64(rnd.Intn(900)-450)
	y, x := int64(lat*1e6), int64(lon*1e6)
	for i := range p {
		dt := 500 + rnd.Int63n(15000)
		ts += dt
		kx, ky = kx+int64(rnd.Intn(5)-2), ky+int64(rnd.Intn(5)-2)
		y += ky * dt * 4626 / 1000000
		x += int64(float64(kx*dt*4626/1000000) / math.Max(0.02, math.Cos(float64(y)/1e6*math.Pi/180)))
		if y = clamp(y, 90e6); x > 180e6 {
			x -= 360e6
		} else if x < -180e6 {
			x += 360e6
		}
		odd := int64(rnd.Intn(2))
		den := (60 - odd) * cprSteps
		r := denseRow{lat: stepE6(nearStep(y, den), den)}
		den = cprLonDen(cprNL(r.lat), odd)
		r.lon = stepE6(nearStep(x, den), den)
		alt += vr * dt / 60000 / 25 * 25
		r.ts, r.alt, r.geom, r.vr, r.rssi = ts, alt, alt+325, vr, -int64(rnd.Intn(300))
		r.gs, r.trk = m.speedHeading(kx, ky)
		r.heightSrc, r.src, r.squawk = "baro", "adsb", "1000"
		p[i] = fromRow(&r, 10, tbLat, tbLon)
	}
	return p
}

func TestDenseTrack(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewSource(4))
	base := func() []Position { return cprTrack(rnd, 200, 50, 8) }
	f := func(v float64) *float64 { return &v }
	n := func(v int64) *int64 { return &v }
	p := base()
	if a, b := len(checkDense(t, "usual", p)), len(encodeTrack(p, tbLat, tbLon, false)); a*3 > b*2 {
		t.Errorf("dense %d bytes, plain %d", a, b)
	}
	checkDense(t, "one position", p[:1])
	for _, q := range [][2]float64{{0.01, 0.01}, {-33.9, 151.2}, {51, 179.95}, {51, -179.95}, {-17, 180}, {89.9, 10}, {-89.9, 10}, {87, 100}, {86.6, -1}} {
		for i := 0; i < 20; i++ {
			checkDense(t, "place", cprTrack(rnd, 100, q[0], q[1]))
		}
	}
	// All of these fit the dense form.
	for name, change := range map[string]func(x *Position){
		"baro":           func(x *Position) { x.AltBaroFt = n(1013) },
		"geom":           func(x *Position) { x.AltGeomFt = n(-7) },
		"no baro":        func(x *Position) { x.AltBaroFt = nil },
		"no geom":        func(x *Position) { x.AltGeomFt = nil },
		"no speed":       func(x *Position) { x.GSKt = nil },
		"no track":       func(x *Position) { x.Track = nil },
		"no rate":        func(x *Position) { x.VRateFpm = nil },
		"no signal":      func(x *Position) { x.RSSI = nil },
		"nothing":        func(x *Position) { *x = Position{TS: x.TS, Lat: x.Lat, Lon: x.Lon} },
		"track 0.01":     func(x *Position) { x.Track = f(123.45) },
		"track 360":      func(x *Position) { x.GSKt, x.Track = f(123.4), f(360) },
		"track 0":        func(x *Position) { x.GSKt, x.Track = f(123.4), f(0) },
		"vertical rate":  func(x *Position) { x.VRateFpm = n(65) },
		"squawk":         func(x *Position) { x.Squawk = "7700" },
		"other text":     func(x *Position) { x.Squawk, x.Src, x.HeightSrc = "ä 7700", "other", "?" },
		"mlat":           func(x *Position) { x.Src, x.Lat, x.Lon = "mlat", 50.123457, 8.765433 },
		"tisb":           func(x *Position) { x.Src = "tisb" },
		"ground":         func(x *Position) { x.HeightSrc, x.GSKt = "ground", f(3.5) },
		"large altitude": func(x *Position) { x.AltBaroFt = n(126750) },
		"a jump":         func(x *Position) { x.Lat, x.Lon = -50, -170 },
		"same time":      func(x *Position) { x.TS -= 1 << 40 },
	} {
		p := base()
		change(&p[77])
		derive(&p[77])
		checkDense(t, name, p)
		change(&p[0])
		derive(&p[0])
		checkDense(t, name+" at the start", p)
	}
	// These do not and stay in the other one.
	for name, change := range map[string]func(p []Position){
		"off the grid":  func(p []Position) { p[5].Lat = 50.12345678 },
		"speed":         func(p []Position) { p[5].GSKt = f(123.456) },
		"minus zero":    func(p []Position) { p[5].RSSI = f(math.Copysign(0, -1)) },
		"infinite":      func(p []Position) { p[5].GSKt = f(math.Inf(1)) },
		"huge altitude": func(p []Position) { p[5].AltBaroFt = n(math.MinInt64) },
		"long text":     func(p []Position) { p[5].Squawk = string(make([]byte, 64)) },
	} {
		p := base()
		change(p)
		derive(&p[5])
		checkTrack(t, name, p, tbLat, tbLon)
		if b := encodeTrack(p, tbLat, tbLon, true); b[0] != trackVersion {
			t.Errorf("%s: version %d", name, b[0])
		}
	}
	p = base()
	if b := encodeTrack(p, tbLat+0.01, tbLon, true); b[0] != trackVersion {
		t.Error("house moved: the distances are lost")
	}
	for i := 0; i < 500; i++ {
		p := randomTrack(rnd, 1+rnd.Intn(300))
		for j := range p {
			if p[j].RSSI != nil && *p[j].RSSI == 0 {
				*p[j].RSSI = 0
			}
		}
		checkDense(t, "random", p)
	}
	// A house with more digits than the grid has.
	p = base()
	for i := range p {
		*p[i].DistM = geo.Haversine(50.1234567891, 8.1234567891, p[i].Lat, p[i].Lon)
	}
	b := encodeTrack(p, 50.1234567891, 8.1234567891, true)
	if got, err := decodeTrack(b); b[0] != trackDense || err != nil || !sameTrack(p, got) {
		t.Errorf("house off the grid: version %d, %v", b[0], err)
	}
}

// Tracks as the service makes them of what a readsb sends.
func TestDenseTrackReadsb(t *testing.T) {
	for _, name := range []string{"sample.ndjson", "sample_readsb.ndjson"} {
		f, err := os.Open("../../testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		es, err := record.Read(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		tr, m := tracker.New(tracker.Config{}), zone.New()
		par := zone.Params{HouseLat: tbLat, HouseLon: tbLon, RadiusM: 600000, HeightToM: 30000}
		tracks := map[uint64][]Position{}
		var clock time.Time
		add := func(evs []zone.Event) {
			for _, e := range evs {
				for _, s := range e.Samples {
					tracks[e.Pass.Key] = append(tracks[e.Pass.Key], sampleRow(s))
				}
			}
		}
		for _, e := range es {
			snap, err := adsb.Parse(e.Body)
			if err != nil {
				continue
			}
			clock = time.UnixMilli(e.T)
			tr.Update(snap, clock)
			add(m.Tick(tr.All(), clock, par))
		}
		add(m.CloseAll(clock))
		n := 0
		for _, p := range tracks {
			if p = inOrder(p); len(p) > 0 {
				checkDense(t, name, p)
				n += len(p)
			}
		}
		if n < 100 {
			t.Errorf("%s: only %d positions", name, n)
		}
	}
}

// The blocks in testdata were written by the first version of each form: they must stay readable, and
// the same track must give the same bytes, on every processor. ADSB_WRITE_TRACKS=1 writes them anew, which
// is right only as long as no release has the form.
func TestTrackBlocksStored(t *testing.T) {
	const want = "6b625571eceafa2b"
	files := []string{"testdata/track_v1.bin", "testdata/track_v2.bin"}
	if os.Getenv("ADSB_WRITE_TRACKS") != "" {
		rnd := rand.New(rand.NewSource(8))
		p := cprTrack(rnd, 250, 50.3, 7.6)
		for i, x := range randomTrack(rnd, 60) { // some from MLAT and with values missing
			if x.RSSI = nil; i < len(p) {
				x.TS = p[4*i].TS
				p[4*i] = x
			}
		}
		for _, name := range files {
			b := encodeTrack(p, tbLat, tbLon, name == "testdata/track_v2.bin")
			if err := os.WriteFile(name, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		p, err := decodeTrack(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := valueSum(p); got != want {
			t.Errorf("%s: values %s, want %s", name, got, want)
		}
		if b[0] == trackDense && !bytes.Equal(encodeTrack(p, tbLat, tbLon, true), b) {
			t.Errorf("%s: packed again the bytes differ", name)
		}
	}
}

// valueSum is a checksum over all values but the distances, which are computed when reading and may
// differ in the last bits from processor to processor.
func valueSum(p []Position) string {
	h := sha256.New()
	for _, x := range p {
		x.DistM = nil
		j, _ := json.Marshal(x)
		h.Write(j)
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}

func TestDenseTrackDamaged(t *testing.T) {
	b := encodeTrack(cprTrack(rand.New(rand.NewSource(5)), 60, 50, 8), tbLat, tbLon, true)
	for i := range b {
		c := append([]byte(nil), b...)
		c[i] ^= 1
		if _, err := decodeTrack(c); err == nil {
			t.Fatalf("byte %d changed: no error", i)
		}
	}
	// Right checksum, wrong content.
	_, raw, err := pack.Unframe(b)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(raw)-trimZero; i++ {
		if _, err := decodeTrack(pack.Frame(trackDense, raw[:i])); !errors.Is(err, pack.ErrDamaged) {
			t.Fatalf("content cut to %d bytes: %v", i, err)
		}
	}
	for i := range raw {
		c := append([]byte(nil), raw...)
		c[i] ^= 0xff
		decodeTrack(pack.Frame(trackDense, c)) // any result, but no panic
	}
	if _, err := decodeTrack(pack.Frame(trackDense, append(append([]byte(nil), raw...), 1, 2, 3, 4, 5, 6))); !errors.Is(err, pack.ErrDamaged) {
		t.Errorf("left over bytes: %v", err)
	}
	// A huge number of positions must not take memory for them.
	w := &pack.Writer{}
	w.Uint(denseMaxRows)
	w.Uint(0)
	w.Float(50)
	w.Float(8)
	w.Int(5)
	if p, err := decodeTrack(pack.Frame(trackDense, w.Bytes())); !errors.Is(err, pack.ErrDamaged) {
		t.Errorf("%d positions from nothing, %v", len(p), err)
	}
}

func FuzzDenseTrack(f *testing.F) {
	rnd := rand.New(rand.NewSource(6))
	for i := 0; i < 5; i++ {
		_, raw, _ := pack.Unframe(encodeTrack(cprTrack(rnd, 1+20*i, 50, 8), tbLat, tbLon, true))
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		p, err := decodeTrack(pack.Frame(trackDense, raw))
		if err != nil {
			return
		}
		// What can be read can be packed again.
		got, err := decodeTrack(encodeTrack(p, tbLat, tbLon, true))
		if err != nil || !sameTrack(p, got) {
			t.Fatalf("%d positions, packed again %d, %v", len(p), len(got), err)
		}
	})
}

func TestDenseMath(t *testing.T) {
	for a := int64(-720); a <= 720; a++ {
		sin, cos := sinCos(a * degUnit / 2)
		s, c := math.Sincos(float64(a) / 2 * math.Pi / 180)
		if math.Abs(float64(sin)/(1<<cordicBits)-s) > 1e-7 || math.Abs(float64(cos)/(1<<cordicBits)-c) > 1e-7 {
			t.Fatalf("%v degrees: %d %d, want %v %v", float64(a)/2, sin, cos, s, c)
		}
	}
	// Speed and heading are those a decoder prints.
	for _, track := range []int64{10, 100} {
		m := trackModel{track: track}
		for x := int64(-700); x <= 700; x += 3 {
			for y := int64(-700); y <= 700; y++ {
				h := math.Atan2(float64(x), float64(y)) * 180 / math.Pi
				if h < 0 {
					h += 360
				}
				gs, trk := m.speedHeading(x, y)
				if gs != int64(math.Round(math.Sqrt(float64(x*x+y*y))*10)) || trk != int64(math.Round(h*float64(track))) {
					t.Fatalf("%d east %d north: %d %d, heading %v", x, y, gs, trk, h)
				}
			}
		}
	}
	for n := 2; n < 60; n++ {
		want := math.Acos(math.Sqrt((1-math.Cos(math.Pi/30))/(1-math.Cos(2*math.Pi/float64(n))))) * 180 / math.Pi
		if math.Abs(want*1e6-float64(cprLat[n])) > 1.001 || cprNL(cprLat[n]) != int64(n) || cprNL(-cprLat[n]-1) != int64(n-1) {
			t.Errorf("%d zones up to %d, want %v", n, cprLat[n], want)
		}
	}
	if cprNL(0) != 59 || cprNL(90e6) != 1 {
		t.Error("zones at the equator or the pole")
	}
}
