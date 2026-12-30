package store

import (
	"fmt"
	"math"

	"adsbwatch/internal/geo"
	"adsbwatch/internal/pack"
)

// The packed form of a track (SPEC 8), all values exact. Height and distance follow from the
// other columns and the house, whose position is in the block; they are stored only where
// they do not (house moved since).

const (
	trackVersion = 1    // deflated columns: quick to write, takes every track
	trackDense   = 2    // about half as large, for ended overflights (densetrack.go)
	llGrid       = 1e6  // steps per degree of the received coordinates
	distTol      = 1e-6 // m; the last bits of a distance depend on the processor
)

// encodeTrack packs positions in time order; lat and lon are the house. dense asks for the dense
// form; a track that does not fit it or would not read back equal gets the other one.
func encodeTrack(p []Position, lat, lon float64, dense bool) []byte {
	if dense {
		if content := encodeDense(p, lat, lon); content != nil {
			if back, _, _, err := decodeDense(content); err == nil && sameTrack(p, back) {
				return pack.Frame(trackDense, content)
			}
		}
	}
	n := len(p)
	w := &pack.Writer{}
	w.Uint(uint64(n))
	w.Float(lat)
	w.Float(lon)
	ts := make([]int64, n)
	prev := int64(0)
	for i := range p {
		ts[i] = p[i].TS
		w.Int(ts[i] - prev)
		prev = ts[i]
	}
	writeCoord(w, ts, func(i int) float64 { return p[i].Lat })
	writeCoord(w, ts, func(i int) float64 { return p[i].Lon })

	ints := func(unit int64, f func(x *Position) *int64) {
		v := make([]*int64, n)
		for i := range p {
			v[i] = f(&p[i])
		}
		w.Ints(v, unit)
	}
	floats := func(f func(x *Position) *float64, grids ...int64) {
		v := make([]*float64, n)
		for i := range p {
			v[i] = f(&p[i])
		}
		w.Floats(v, grids...)
	}
	texts := func(f func(x *Position) string) {
		v := make([]string, n)
		for i := range p {
			v[i] = f(&p[i])
		}
		w.Strings(v)
	}
	ints(25, func(x *Position) *int64 { return x.AltBaroFt })
	ints(25, func(x *Position) *int64 { // difference to the barometric altitude
		if x.AltGeomFt == nil || x.AltBaroFt == nil {
			return x.AltGeomFt
		}
		d := *x.AltGeomFt - *x.AltBaroFt
		return &d
	})
	texts(func(x *Position) string { return x.HeightSrc })
	texts(func(x *Position) string { return x.Src })
	texts(func(x *Position) string { return x.Squawk })
	floats(func(x *Position) *float64 { return x.GSKt }, 10)
	ints(64, func(x *Position) *int64 { return x.VRateFpm })
	floats(func(x *Position) *float64 { return x.Track }, 10, 100)
	floats(func(x *Position) *float64 { return x.RSSI }, 10)

	ownHeight, ownDist := false, false
	for i := range p {
		h, d := trackHeight(&p[i]), geo.Haversine(lat, lon, p[i].Lat, p[i].Lon)
		if (h == nil) != (p[i].HeightM == nil) || (h != nil && math.Float64bits(*h) != math.Float64bits(*p[i].HeightM)) {
			ownHeight = true
		}
		if p[i].DistM == nil || !(math.Abs(d-*p[i].DistM) <= distTol) {
			ownDist = true
		}
	}
	optional := func(own bool, f func(x *Position) *float64) {
		if !own {
			w.Uint(0)
			return
		}
		w.Uint(1)
		floats(f)
	}
	optional(ownHeight, func(x *Position) *float64 { return x.HeightM })
	optional(ownDist, func(x *Position) *float64 { return x.DistM })
	return pack.Seal(trackVersion, w.Bytes())
}

// decodeTrack reads a block of encodeTrack.
func decodeTrack(b []byte) ([]Position, error) {
	p, _, _, err := decodeTrackHouse(b)
	return p, err
}

// decodeTrackHouse also returns the house the block was packed with.
func decodeTrackHouse(b []byte) (p []Position, lat, lon float64, err error) {
	version, content, err := pack.Unframe(b)
	if err != nil {
		return nil, 0, 0, err
	}
	switch version {
	case trackVersion:
	case trackDense:
		return decodeDense(content)
	default:
		return nil, 0, 0, fmt.Errorf("track block: unknown version %d", version)
	}
	raw, err := pack.Inflate(content)
	if err != nil {
		return nil, 0, 0, err
	}
	r := pack.NewReader(raw)
	n := r.Count()
	lat, lon = r.Float(), r.Float()
	ts := make([]int64, n)
	prev := int64(0)
	for i := range ts {
		prev += r.Int()
		ts[i] = prev
	}
	lats, lons := readCoord(r, ts), readCoord(r, ts)
	baro, geom := r.Ints(n), r.Ints(n)
	heightSrc, src, squawk := r.Strings(n), r.Strings(n), r.Strings(n)
	gs, vrate, track, rssi := r.Floats(n), r.Ints(n), r.Floats(n), r.Floats(n)
	var heights, dists []*float64
	if r.Uint() != 0 {
		heights = r.Floats(n)
	}
	if r.Uint() != 0 {
		dists = r.Floats(n)
	}
	if err := r.Close(); err != nil {
		return nil, 0, 0, err
	}
	out := make([]Position, n)
	for i := range out {
		if geom[i] != nil && baro[i] != nil {
			*geom[i] += *baro[i]
		}
		out[i] = Position{TS: ts[i], Lat: lats[i], Lon: lons[i], AltBaroFt: baro[i], AltGeomFt: geom[i],
			HeightSrc: heightSrc[i], GSKt: gs[i], Track: track[i], VRateFpm: vrate[i], Squawk: squawk[i],
			RSSI: rssi[i], Src: src[i]}
		if heights != nil {
			out[i].HeightM = heights[i]
		} else {
			out[i].HeightM = trackHeight(&out[i])
		}
		if dists != nil {
			out[i].DistM = dists[i]
		} else {
			d := geo.Haversine(lat, lon, lats[i], lons[i])
			out[i].DistM = &d
		}
	}
	return out, lat, lon, nil
}

// trackHeight is the height that follows from the altitude named by HeightSrc (geo.FlightAltM).
func trackHeight(x *Position) *float64 {
	var ft *int64
	switch geo.HeightSource(x.HeightSrc) {
	case geo.SourceGround:
		ft = new(int64)
	case geo.SourceBaro:
		ft = x.AltBaroFt
	case geo.SourceGPS:
		ft = x.AltGeomFt
	}
	if ft == nil {
		return nil
	}
	h := float64(*ft) * geo.FeetToM
	return &h
}

// writeCoord writes a coordinate as differences to the straight flight, in full if a value is
// not on the grid.
func writeCoord(w *pack.Writer, ts []int64, f func(i int) float64) {
	c := make([]int64, len(ts))
	for i := range c {
		q, ok := pack.OnGrid(f(i), llGrid)
		if !ok {
			w.Uint(0)
			for j := range ts {
				w.Float(f(j))
			}
			return
		}
		c[i] = q
	}
	w.Uint(llGrid)
	for i := range c {
		w.Int(c[i] - straight(c, ts, i))
	}
}

func readCoord(r *pack.Reader, ts []int64) []float64 {
	grid := int64(r.Uint())
	out, c := make([]float64, len(ts)), make([]int64, len(ts))
	for i := range out {
		if grid == 0 {
			out[i] = r.Float()
			continue
		}
		c[i] = straight(c, ts, i) + r.Int()
		out[i] = pack.FromGrid(c[i], grid)
	}
	return out
}

// straight predicts value i by straight flight from the two before it (whole numbers, so
// that every processor gets the same).
func straight(c, ts []int64, i int) int64 {
	switch {
	case i == 0:
		return 0
	case i == 1 || ts[i-1] == ts[i-2]:
		return c[i-1]
	}
	dt, d0 := ts[i]-ts[i-1], ts[i-1]-ts[i-2]
	if dt > 4*d0 {
		dt = 4 * d0
	}
	return c[i-1] + (c[i-1]-c[i-2])*dt/d0
}
