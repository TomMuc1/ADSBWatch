package store

import (
	"compress/flate"
	"encoding/base64"
	"encoding/binary"
	"io"
	"math"
	"math/bits"
	"strings"
	"sync"

	"adsbwatch/internal/geo"
	"adsbwatch/internal/pack"
)

// The dense form of a track (SPEC 8): the same values as the other one, bit for bit, but each is
// predicted from the ones before it and only the surprise is stored (rangecoder.go). Two facts save
// most: an ADS-B position is a whole number of steps on the CPR grid the aircraft sent (decoders
// print far more digits than were sent), and speed and heading come from two whole numbers, the
// knots to the east and to the north. The chances every track starts with are in trackprior.go.
//
// All of this is written to disk: changing a prediction, a context or the prior needs a new version.

const (
	denseMaxRows  = 1 << 20
	denseMaxValue = 1 << 40 // of a column
	denseMaxText  = 63
	maxKnots      = 1 << 20
	priorAge      = 8 // bits a well known chance counts as

	cprSteps = 131072
	fullE6   = 360000000 // millionths of a degree, the unit of the coordinates here
)

// Contexts, each the first of a group.
var (
	denseCtx int // number of all contexts

	cTrack100 = contexts(1)
	cLong     = contexts(4)
	cMS       = contexts(4 * intCtx)
	cWord     = contexts(3 * 8)
	cDT       = contexts(24 * intCtx)
	cNull     = contexts(6 * 4)
	cSame     = contexts(3)
	cOffVR    = contexts(1)
	cOffAlt   = contexts(1)
	cOffGeom  = contexts(1)
	cOff      = contexts(intCtx)
	cAlt      = contexts(12 * intCtx)
	cGeom     = contexts(intCtx)
	cKnots    = contexts(1)
	cVX       = contexts(8 * intCtx)
	cVY       = contexts(12 * intCtx)
	cGS       = contexts(4 * intCtx)
	cTrk      = contexts(4 * intCtx)
	cVR       = contexts(6 * intCtx)
	cRSSI     = contexts(4 * intCtx)
	cGrid     = contexts(2)
	cSameNL   = contexts(1)
	cOdd      = contexts(1)
	cMain     = contexts(16 * intCtx)
	cCross    = contexts(16 * intCtx)
	cAbs      = contexts(2 * intCtx) // never learnt: they would tell where the prior comes from
)

func contexts(n int) int {
	first := denseCtx
	denseCtx += n
	return first
}

var (
	priorOnce sync.Once
	prior     []prob
)

// densePrior returns the contexts a track starts with: the chances learnt from many tracks.
func densePrior() []prob {
	priorOnce.Do(func() {
		b, err := io.ReadAll(flate.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(trackPrior))))
		if err != nil || len(b) != 2*denseCtx {
			panic("trackprior.go does not belong to this version")
		}
		prior = make([]prob, denseCtx)
		for i := range prior {
			v := binary.LittleEndian.Uint16(b[2*i:])
			prior[i].p = v &^ 1
			if v&1 != 0 { // learnt from many bits: adapt more slowly
				prior[i].n = priorAge
			}
		}
	})
	return append([]prob(nil), prior...)
}

// Bits of denseRow.null.
const (
	nullAlt = 1 << iota
	nullGeom
	nullGS
	nullTrk
	nullVR
	nullRSSI
	nullCols = iota
)

// denseRow is a position in whole numbers. While coding, an empty value holds its prediction.
type denseRow struct {
	ts, lat, lon                 int64
	alt, geom, gs, trk, vr, rssi int64
	null                         uint8
	heightSrc, src, squawk       string
}

// toRows brings positions into whole numbers; track is the grid of the headings. ok is false if a
// value does not fit exactly, or if height or distance do not follow from the rest.
func toRows(p []Position, lat, lon float64) (r []denseRow, track int64, ok bool) {
	ok = true
	grid := func(f *float64, g int64, empty uint8, null *uint8) int64 {
		if f == nil {
			*null |= empty
			return 0
		}
		q, fits := pack.OnGrid(*f, g)
		ok = ok && fits && abs64(q) <= denseMaxValue
		return q
	}
	whole := func(v *int64, empty uint8, null *uint8) int64 {
		if v == nil {
			*null |= empty
			return 0
		}
		ok = ok && *v >= -denseMaxValue && *v <= denseMaxValue
		return *v
	}
	track = 10
	for i := range p {
		if p[i].Track != nil {
			if _, fits := pack.OnGrid(*p[i].Track, 10); !fits {
				track = 100
				break
			}
		}
	}
	r = make([]denseRow, len(p))
	for i := range p {
		x, y := &p[i], &r[i]
		y.ts, y.heightSrc, y.src, y.squawk = x.TS, x.HeightSrc, x.Src, x.Squawk
		y.lat, y.lon = grid(&x.Lat, llGrid, 0, &y.null), grid(&x.Lon, llGrid, 0, &y.null)
		y.alt, y.geom = whole(x.AltBaroFt, nullAlt, &y.null), whole(x.AltGeomFt, nullGeom, &y.null)
		y.gs, y.trk = grid(x.GSKt, 10, nullGS, &y.null), grid(x.Track, track, nullTrk, &y.null)
		y.vr, y.rssi = whole(x.VRateFpm, nullVR, &y.null), grid(x.RSSI, 10, nullRSSI, &y.null)
		if !ok || len(x.HeightSrc) > denseMaxText || len(x.Src) > denseMaxText || len(x.Squawk) > denseMaxText ||
			!sameFloat(trackHeight(x), x.HeightM) ||
			x.DistM == nil || !(math.Abs(geo.Haversine(lat, lon, x.Lat, x.Lon)-*x.DistM) <= distTol) {
			return nil, 0, false
		}
	}
	return r, track, true
}

// fromRow is the reverse of toRows for one position.
func fromRow(y *denseRow, track int64, lat, lon float64) Position {
	x := Position{TS: y.ts, Lat: pack.FromGrid(y.lat, llGrid), Lon: pack.FromGrid(y.lon, llGrid),
		HeightSrc: y.heightSrc, Src: y.src, Squawk: y.squawk}
	whole := func(v int64, empty uint8) *int64 {
		if y.null&empty != 0 {
			return nil
		}
		return &v
	}
	grid := func(v, g int64, empty uint8) *float64 {
		if y.null&empty != 0 {
			return nil
		}
		f := pack.FromGrid(v, g)
		return &f
	}
	x.AltBaroFt, x.AltGeomFt, x.VRateFpm = whole(y.alt, nullAlt), whole(y.geom, nullGeom), whole(y.vr, nullVR)
	x.GSKt, x.Track, x.RSSI = grid(y.gs, 10, nullGS), grid(y.trk, track, nullTrk), grid(y.rssi, 10, nullRSSI)
	x.HeightM = trackHeight(&x)
	d := geo.Haversine(lat, lon, x.Lat, x.Lon)
	x.DistM = &d
	return x
}

// encodeDense returns the content of a dense block, nil if the track does not fit.
func encodeDense(p []Position, lat, lon float64) []byte {
	if len(p) == 0 || len(p) > denseMaxRows {
		return nil
	}
	r, track, ok := toRows(p, lat, lon)
	if !ok {
		return nil
	}
	w := &pack.Writer{}
	w.Uint(uint64(len(r)))
	qlat, ok1 := pack.OnGrid(lat, llGrid)
	qlon, ok2 := pack.OnGrid(lon, llGrid)
	if ok1 && ok2 {
		w.Uint(llGrid)
		w.Int(qlat)
		w.Int(qlon)
	} else {
		w.Uint(0)
		w.Float(lat)
		w.Float(lon)
	}
	w.Int(r[0].ts)
	c := newEncoder(densePrior())
	codeTrack(c, r, track, lat, lon)
	return append(w.Bytes(), c.finish()...)
}

// codeTrack writes the rows, whose empty values it changes.
func codeTrack(c *rcoder, r []denseRow, track int64, lat, lon float64) {
	m := newTrackModel(c, r[0].ts, lat, lon)
	m.track = track
	m.begin()
	for i := range r {
		m.row(&r[i])
	}
}

// decodeDense reads the content of encodeDense, also the house it was packed with.
func decodeDense(content []byte) (out []Position, lat, lon float64, err error) {
	r := pack.NewReader(content)
	n := r.Uint()
	if grid := int64(r.Uint()); grid != 0 {
		lat, lon = pack.FromGrid(r.Int(), grid), pack.FromGrid(r.Int(), grid)
	} else {
		lat, lon = r.Float(), r.Float()
	}
	ts := r.Int()
	rest := r.Rest()
	if r.Close() != nil || n > denseMaxRows {
		return nil, 0, 0, pack.ErrDamaged
	}
	c := newDecoder(densePrior(), rest)
	m := newTrackModel(c, ts, lat, lon)
	m.begin()
	for i := uint64(0); i < n; i++ { // out grows with what is read: n may be damaged
		var x denseRow
		m.row(&x)
		if c.overrun() {
			return nil, 0, 0, pack.ErrDamaged
		}
		out = append(out, fromRow(&x, m.track, lat, lon))
	}
	if !c.close() {
		return nil, 0, 0, pack.ErrDamaged
	}
	return out, lat, lon, nil
}

// trackModel codes a track row by row, the same way in both directions: a row is read when
// encoding and filled in when decoding.
type trackModel struct {
	c     *rcoder
	track int64 // grid of the headings: 10 or 100 steps per degree
	first bool
	p     denseRow // the row before

	dt     int64 // ms between the last two rows
	offMS  int64 // what dt had besides whole tenths of a second
	altOff int   // size of the last surprise in altitude
	kx, ky int64 // the last velocity in whole knots east and north
	vx, vy int64 // the same in 1/16 kt
	grid   bool  // the last position was on the CPR grid
}

func newTrackModel(c *rcoder, ts int64, lat, lon float64) *trackModel {
	near := func(v float64) int64 {
		if !(math.Abs(v) <= 360) {
			return 0
		}
		return int64(math.Round(v * llGrid))
	}
	return &trackModel{c: c, first: true, p: denseRow{ts: ts, lat: near(lat), lon: near(lon)}}
}

func (m *trackModel) begin() {
	if m.c.bit(cTrack100, m.track == 100) {
		m.track = 100
	} else {
		m.track = 10
	}
}

func (m *trackModel) row(x *denseRow) {
	c, p := m.c, &m.p
	if m.first {
		x.ts = p.ts
	} else {
		// Times are tenths of a second before a poll, whose own milliseconds hardly change.
		d := x.ts - p.ts
		k := divRound(d, 100)
		if c.bit(cLong+b2i(m.dt >= 30000)+2*b2i(p.alt >= 10000), k >= 300) {
			k = 300 + c.int(cDT+23*intCtx, k-300)
		} else {
			k = c.int(cDT+intCtx*size(m.dt/100, 22), k)
		}
		m.offMS = c.int(cMS+intCtx*size(m.offMS, 3), d-k*100)
		m.dt = k*100 + m.offMS
		x.ts = p.ts + m.dt
	}
	for k := 0; k < nullCols; k++ {
		if c.bit(cNull+4*k+int(p.null>>uint(k)&1), x.null>>uint(k)&1 != 0) {
			x.null |= 1 << uint(k)
		}
	}
	x.heightSrc = m.text(0, x.heightSrc, p.heightSrc)
	x.src = m.text(1, x.src, p.src)
	x.squawk = m.text(2, x.squawk, p.squawk)

	// The vertical rate, then the altitude it leads to.
	if x.null&nullVR == 0 {
		x.vr = m.stepped(cOffVR, cVR+intCtx*size(p.vr/64, 5), x.vr, p.vr, 64)
	} else {
		x.vr = p.vr
	}
	if x.null&nullAlt == 0 {
		pred := p.alt + divRound((x.vr+p.vr)*m.dt, 120000)
		x.alt = m.stepped(cOffAlt, cAlt+intCtx*(m.altOff+6*b2i(x.vr != 0 || p.vr != 0)), x.alt, pred, 25)
		m.altOff = size(divRound(x.alt-pred, 25), 5)
	} else {
		x.alt = p.alt
	}
	if x.null&nullGeom == 0 {
		x.geom = x.alt + m.stepped(cOffGeom, cGeom, x.geom-x.alt, p.geom-p.alt, 25)
	} else {
		x.geom = p.geom - p.alt + x.alt
	}

	vx, vy := m.vx, m.vy
	m.velocity(x)
	if m.first {
		vx, vy = m.vx, m.vy
	}
	if x.null&nullRSSI == 0 {
		x.rssi = p.rssi + c.int(cRSSI+intCtx*size(m.dt/1000, 3), x.rssi-p.rssi)
	} else {
		x.rssi = p.rssi
	}
	m.position(x, clamp(vx+m.vx, 32*maxKnots), clamp(vy+m.vy, 32*maxKnots))
	m.p, m.first = *x, false
}

// size is the number of bits of v, at most limit.
func size(v int64, limit int) int {
	if n := bits.Len64(uint64(abs64(v))); n < limit {
		return n
	}
	return limit
}

// denseWords are the usual texts of a track; others are written out.
var denseWords = [...]string{"", "baro", "gps", "ground", "adsb", "mlat", "tisb"}

func (m *trackModel) text(col int, s, prev string) string {
	c := m.c
	if c.bit(cSame+col, s == prev) {
		return prev
	}
	w := 0
	for w < len(denseWords) && denseWords[w] != s {
		w++
	}
	node := 1
	for k := 2; k >= 0; k-- {
		node = node<<1 | b2i(c.bit(cWord+8*col+node, w>>uint(k)&1 != 0))
	}
	if w = node - 8; w < len(denseWords) {
		return denseWords[w]
	}
	b := []byte(s)
	if n := int(c.raw(uint64(len(s)), 6)); c.dec {
		b = make([]byte, n)
	}
	for i := range b {
		b[i] = byte(c.raw(uint64(b[i]), 8))
	}
	return string(b)
}

// stepped codes a value in steps of unit, with a flag for the ones in between.
func (m *trackModel) stepped(off, ctx int, v, pred, unit int64) int64 {
	if m.c.bit(off, v%unit != 0) {
		return pred + m.c.int(cOff, v-pred)
	}
	k := divRound(pred, unit)
	return (k + m.c.int(ctx, v/unit-k)) * unit
}

// speedHeading gives speed and heading as decoders print them for whole knots east and north.
func (m *trackModel) speedHeading(kx, ky int64) (gs, trk int64) {
	kx, ky = clamp(kx, maxKnots), clamp(ky, maxKnots)
	return rootRound(uint64(kx*kx+ky*ky) * 100), divRound(heading(kx, ky)*m.track, degUnit)
}

// wholeKnots looks for the whole knots that give speed and heading of x.
func (m *trackModel) wholeKnots(x *denseRow) (kx, ky int64, ok bool) {
	sin, cos := sinCos(x.trk * (degUnit / m.track))
	gs := clamp(x.gs, 10*maxKnots)
	cx, cy := divRound(sin*gs, 10<<cordicBits), divRound(cos*gs, 10<<cordicBits)
	for kx = cx - 1; kx <= cx+1; kx++ {
		for ky = cy - 1; ky <= cy+1; ky++ {
			if rootRound(uint64(kx*kx+ky*ky)*100) != x.gs {
				continue
			}
			if _, trk := m.speedHeading(kx, ky); trk == x.trk {
				return kx, ky, true
			}
		}
	}
	return 0, 0, false
}

func (m *trackModel) velocity(x *denseRow) {
	c, p := m.c, &m.p
	if x.null&(nullGS|nullTrk) != 0 {
		if x.null&nullGS == 0 {
			x.gs = p.gs + c.int(cGS, x.gs-p.gs)
		} else {
			x.gs = p.gs
		}
		if x.null&nullTrk == 0 {
			x.trk = p.trk + c.int(cTrk, x.trk-p.trk)
		} else {
			x.trk = p.trk
		}
		return
	}
	var kx, ky int64
	whole := false
	if !c.dec {
		kx, ky, whole = m.wholeKnots(x)
	}
	if c.bit(cKnots, whole) {
		k := size(m.dt/1000, 7)
		dx := c.int(cVX+intCtx*k, kx-m.kx)
		kx = m.kx + dx
		ky = m.ky + c.int(cVY+intCtx*(size(dx, 5)+6*b2i(k > 3)), ky-m.ky)
		x.gs, x.trk = m.speedHeading(kx, ky)
		m.kx, m.ky, m.vx, m.vy = kx, ky, 16*kx, 16*ky
		return
	}
	k := size(m.dt/1000, 7) / 2
	x.gs = p.gs + c.int(cGS+intCtx*k, x.gs-p.gs)
	// The heading the short way round; 360 degrees, which some decoders print, stays apart from 0.
	full := 360 * m.track
	turn := func(d int64) int64 {
		t := p.trk + d
		if t < 0 {
			t += full
		} else if t > full {
			t -= full
		}
		return t
	}
	d := x.trk - p.trk
	for _, e := range [...]int64{d - full, d + full} {
		if abs64(e) < abs64(d) && turn(e) == x.trk {
			d = e
		}
	}
	x.trk = turn(c.int(cTrk+intCtx*k, d))
	sin, cos := sinCos(x.trk * (degUnit / m.track))
	gs := clamp(x.gs, 10*maxKnots)
	m.vx, m.vy = divRound(sin*gs, 10<<(cordicBits-4)), divRound(cos*gs, 10<<(cordicBits-4))
	m.kx, m.ky = divRound(m.vx, 16), divRound(m.vy, 16)
}

// position codes the coordinates; vx and vy are the mean velocity since the last row in 1/32 kt.
func (m *trackModel) position(x *denseRow, vx, vy int64) {
	c, p := m.c, &m.p
	odd := int64(0)
	grid := false
	if !c.dec {
		if grid = onCPR(x, 0); !grid {
			if grid = onCPR(x, 1); grid {
				odd = 1
			}
		}
	}
	grid = c.bit(cGrid+b2i(m.grid), grid)
	m.grid = grid
	latDen, lonDen := int64(fullE6), func(int64) int64 { return fullE6 }
	if grid {
		odd = int64(b2i(c.bit(cOdd, odd == 1)))
		latDen = (60 - odd) * cprSteps
		lonDen = func(nl int64) int64 { return cprLonDen(nl, odd) }
	}
	// code codes a coordinate as steps of its grid away from the predicted one.
	code := func(v *int64, ctx int, pred, den int64) {
		k := nearStep(pred, den)
		*v = stepE6(k+c.int(ctx, nearStep(*v, den)-k), den)
	}
	if m.first {
		code(&x.lat, cAbs, p.lat, latDen)
		code(&x.lon, cAbs+intCtx, p.lon, lonDen(cprNL(x.lat)))
		return
	}
	// 1 kt is 4.626213 millionths of a degree of latitude per second.
	_, cos := sinCos(p.lat * (degUnit / llGrid))
	if cos >>= cordicBits - 12; cos < 64 {
		cos = 0
	}
	way := func(v, ms int64) int64 { return v * clamp(ms, 1<<31) / 32 * 4626 / 1000000 }
	wayLon := func(ms int64) int64 {
		if cos == 0 {
			return 0
		}
		return way(vx, ms) * 4096 / cos
	}
	k := size(m.dt/500, 7) + 8*b2i(!grid)
	// The time is known to 0.1 s at best, so an aircraft seems ahead of or behind its way. The
	// coordinate that changes more tells by how much (ms); the other one is predicted with it.
	if abs64(vy) >= abs64(vx) {
		pred := p.lat + way(vy, m.dt)
		code(&x.lat, cMain+intCtx*k, pred, latDen)
		ahead := int64(0)
		if vy != 0 {
			ahead = clamp(divRound((x.lat-pred)*32*1000000, vy*4626), 5000)
		}
		code(&x.lon, cCross+intCtx*k, p.lon+wayLon(m.dt+ahead), lonDen(cprNL(x.lat)))
		return
	}
	// Longitude first: its grid depends on the latitude, usually it is that of the predicted one.
	predLat, predLon := p.lat+way(vy, m.dt), p.lon+wayLon(m.dt)
	nl := cprNL(predLat)
	if grid && !c.bit(cSameNL, cprNL(x.lat) == nl) {
		code(&x.lat, cAbs, predLat, latDen)
		code(&x.lon, cAbs+intCtx, predLon, lonDen(cprNL(x.lat)))
		return
	}
	code(&x.lon, cMain+intCtx*k, predLon, lonDen(nl))
	ahead := clamp(divRound((x.lon-predLon)*32*cos/4096*1000000, vx*4626), 5000)
	code(&x.lat, cCross+intCtx*k, p.lat+way(vy, m.dt+ahead), latDen)
}

// cprLat[n] is the latitude in millionths of a degree up to which there are at least n zones of
// longitude (the usual table of all decoders).
var cprLat = [60]int64{2: 87000000, 86535369, 85755416, 84891661, 83991735, 83071994, 82139569, 81198013, 80249232, 79294282,
	78333740, 77367894, 76396843, 75420562, 74438934, 73451774, 72458845, 71459864, 70454510, 69442426, 68423220, 67396467, 66361710,
	65318453, 64266165, 63204274, 62132166, 61049177, 59954592, 58847637, 57727473, 56593187, 55443784, 54278174, 53095161, 51893424,
	50671501, 49427764, 48160391, 46867332, 45546267, 44194549, 42809140, 41386518, 39922566, 38412418, 36850251, 35228995, 33539934,
	31772097, 29911356, 27938987, 25829247, 23545044, 21029394, 18186263, 14828174, 10470471}

// cprNL is the number of longitude zones at a latitude.
func cprNL(lat int64) int64 {
	lat = abs64(lat)
	lo, hi := 1, len(cprLat) // at least lo zones, fewer than hi
	for hi-lo > 1 {
		if n := (lo + hi) / 2; lat <= cprLat[n] {
			lo = n
		} else {
			hi = n
		}
	}
	return int64(lo)
}

// cprLonDen is the number of steps in 360 degrees of longitude.
func cprLonDen(nl, odd int64) int64 {
	if nl -= odd; nl < 1 {
		nl = 1
	}
	return nl * cprSteps
}

// onCPR reports whether a position is on the grid of the even (0) or odd (1) messages.
func onCPR(x *denseRow, odd int64) bool {
	if den := (60 - odd) * cprSteps; stepE6(nearStep(x.lat, den), den) != x.lat {
		return false
	}
	den := cprLonDen(cprNL(x.lat), odd)
	return stepE6(nearStep(x.lon, den), den) == x.lon
}

// stepE6 is step k of a grid with den steps in 360 degrees, in millionths of a degree, rounded
// as printed (halves to the even number).
func stepE6(k, den int64) int64 {
	n := k * fullE6
	q := n / den
	r := n - q*den
	if r < 0 {
		q, r = q-1, r+den
	}
	if 2*r > den || (2*r == den && q&1 != 0) {
		q++
	}
	return q
}

func nearStep(v, den int64) int64 { return divRound(v*den, fullE6) }
