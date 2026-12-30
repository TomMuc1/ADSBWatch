package store

import (
	"database/sql"
	"encoding/binary"
	"math"
	"sort"
)

// The statistics over everything ("max") do not even read the packed overflights: each packed day
// also has its sums (pass_sums, formed and dropped together with pass_days). They give the same
// result; what sums cannot say, the few overflights in question are looked up for:
//   - the time in the zone and the altitudes are all there, so that median and fields are exact;
//   - the distances are counted in bins of distBinM. The exact ones of the bin that holds the
//     median, and of those cut by the limit of a field, come from the index passes_min_dist_m.
// A day that a step or the range divides is read from its packed overflights.

const (
	distBinM   = 250
	quarterMS  = 15 * 60 * 1000 // every time zone is a whole number of quarters off UTC
	daySumsVer = 1
)

// daySum is what the statistics need of a whole day.
type daySum struct {
	n, mil, gov         int
	quarters            []int64 // overflights by quarter of an hour
	types, ops          []int32 // numbers of the texts in the query
	typeN, opN          []int64
	heights             []float64
	heightN             []int64
	dist                []int64 // by distBinM
	hexes, hexN         []int64
	durs                []int64
	lowest, nearest     topList
	missions, emergency latest
	longest, longestMS  int64 // of equal ones the last, longestMS -1 = none
}

// appendColumn appends a column of numbers: how many, the bytes per number, the numbers.
func appendColumn(b []byte, v []int64) []byte {
	max := int64(0)
	for _, x := range v {
		max = max64(max, x)
	}
	w := 1
	for ; w < 8 && max>>(8*w) != 0; w++ {
	}
	b = append(binary.AppendUvarint(b, uint64(len(v))), byte(w))
	for _, x := range v {
		for k := 0; k < w; k++ {
			b = append(b, byte(x>>(8*k)))
		}
	}
	return b
}

// sealDaySum forms the sums of the rows of the day that starts at start (ms), nil if they cannot say
// everything (the day is then always read from its overflights).
func sealDaySum(rows []statRow, start int64, types, ops []string) []byte {
	s := daySum{longestMS: -1, quarters: make([]int64, dayMS/quarterMS), typeN: make([]int64, len(types)), opN: make([]int64, len(ops))}
	heights, hexes := map[float64]int64{}, map[int32]int64{}
	for i := range rows {
		r := &rows[i]
		s.quarters[(r.ts-start)/quarterMS]++
		hexes[r.hex]++
		if r.flags&flagMil != 0 {
			s.mil++
		}
		if r.flags&flagGov != 0 {
			s.gov++
		}
		if r.flags&(flagMil|flagGov) != 0 {
			s.missions.add(r.id)
		}
		if r.flags&flagEmergency != 0 {
			s.emergency.add(r.id)
		}
		if r.typ >= 0 {
			s.typeN[r.typ]++
		}
		if r.op >= 0 {
			s.opN[r.op]++
		}
		if r.height == r.height {
			heights[r.height]++
			s.lowest.add(r.id, r.height)
		}
		if r.dist == r.dist {
			if !(r.dist >= 0 && r.dist < 4e7) { // no distance on this planet
				return nil
			}
			for int(r.dist/distBinM) >= len(s.dist) {
				s.dist = append(s.dist, 0)
			}
			s.dist[int(r.dist/distBinM)]++
			s.nearest.add(r.id, r.dist)
		}
		if r.dur >= 0 {
			s.durs = append(s.durs, r.dur)
			if r.dur >= s.longestMS {
				s.longest, s.longestMS = r.id, r.dur
			}
		}
	}
	for h := range heights {
		s.heights = append(s.heights, h)
	}
	sort.Float64s(s.heights)
	for _, h := range s.heights {
		s.heightN = append(s.heightN, heights[h])
	}
	for h := range hexes {
		s.hexes = append(s.hexes, int64(h))
	}
	sort.Slice(s.hexes, func(i, j int) bool { return s.hexes[i] < s.hexes[j] })
	prev := int64(0)
	for i, h := range s.hexes {
		s.hexN = append(s.hexN, hexes[int32(h)])
		s.hexes[i], prev = h-prev, h // differences take a byte or two
	}

	b := make([]byte, dayBlockFrame, 32<<10)
	float := func(f float64) { b = binary.LittleEndian.AppendUint64(b, math.Float64bits(f)) }
	b = appendColumn(b, []int64{int64(len(rows)), int64(s.mil), int64(s.gov), s.longest, s.longestMS + 1})
	b = appendColumn(b, s.quarters)
	b = appendTexts(appendTexts(b, types), ops)
	b = appendColumn(appendColumn(b, s.typeN), s.opN)
	b = appendColumn(b, s.heightN)
	for _, h := range s.heights {
		float(h)
	}
	b = appendColumn(b, s.dist)
	b = appendColumn(appendColumn(b, s.hexes), s.hexN)
	b = appendColumn(b, s.durs)
	b = appendColumn(appendColumn(b, s.missions), s.emergency)
	for _, l := range []topList{s.lowest, s.nearest} {
		b = appendColumn(b, l.ids())
		for _, e := range l {
			float(e.v)
		}
	}
	return sealFrame(b, daySumsVer)
}

// sumsPerStep is the number of days sumNextDays does in one transaction.
const sumsPerStep = 20

// sumNextDays forms the sums of packed days that have none. more says whether others may follow.
func (d *DB) sumNextDays() (more bool, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT day, data FROM pass_days WHERE day NOT IN (SELECT day FROM pass_sums)
		AND day NOT IN (SELECT day FROM pass_dirty) ORDER BY day LIMIT ?`, sumsPerStep)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type sealed struct {
		day  int64
		data []byte
	}
	var out []sealed
	for rows.Next() {
		var day int64
		var data []byte
		if err := rows.Scan(&day, &data); err != nil {
			return false, err
		}
		x := sealed{day, []byte{}} // empty: the day has no sums, or its block is damaged
		var types, ops statTexts
		if frameOK(data, dayBlockVer) {
			if b, ok := openDayBlock(data, &types, &ops); ok {
				list := make([]statRow, 0, b.n)
				b.each(day*dayMS, day*dayMS, (day+1)*dayMS, func(r *statRow) { list = append(list, *r) })
				if s := sealDaySum(list, day*dayMS, types.list, ops.list); s != nil {
					x.data = s
				}
			}
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return false, err
	}
	rows.Close()
	for _, x := range out {
		if _, err := tx.Exec(`INSERT INTO pass_sums(day, data) VALUES (?, ?)`, x.day, x.data); err != nil {
			return false, err
		}
	}
	return len(out) == sumsPerStep, tx.Commit()
}

// openDaySum takes a block apart whose frame has been checked; ok is false if it is damaged.
func openDaySum(b []byte, types, ops *statTexts) (*daySum, bool) {
	r := blockReader{b: b[dayBlockFrame:]}
	column := func() []int64 {
		n := r.uint()
		c := numCol{w: r.width()}
		if c.b = r.take(n * c.w); r.bad {
			return nil
		}
		out := make([]int64, n)
		for i := range out {
			out[i] = c.at(i)
		}
		return out
	}
	s := &daySum{}
	head := column()
	s.quarters = column()
	s.types, s.ops = r.texts(types), r.texts(ops)
	s.typeN, s.opN = column(), column()
	s.heightN = column()
	s.heights = r.floats(len(s.heightN))
	s.dist = column()
	s.hexes, s.hexN = column(), column()
	s.durs = column()
	s.missions, s.emergency = column(), column()
	for _, l := range []*topList{&s.lowest, &s.nearest} {
		ids := column()
		for i, v := range r.floats(len(ids)) {
			*l = append(*l, topEntry{ids[i], v})
		}
	}
	if r.bad || len(r.b) != 0 || len(head) != 5 || len(s.quarters) != int(dayMS/quarterMS) || len(s.hexes) != len(s.hexN) ||
		len(s.types) != len(s.typeN)+1 || len(s.ops) != len(s.opN)+1 {
		return nil, false
	}
	s.n, s.mil, s.gov, s.longest, s.longestMS = int(head[0]), int(head[1]), int(head[2]), head[3], head[4]-1
	prev := int64(0)
	for i := range s.hexes {
		prev += s.hexes[i]
		s.hexes[i] = prev
	}
	return s, true
}

// indexedDists returns the closest distances of the overflights in [lo, hi] that belong to bin, ascending.
func indexedDists(tx *sql.Tx, bin int, lo, hi float64) ([]float64, error) {
	rows, err := tx.Query(`SELECT min_dist_m FROM passes INDEXED BY passes_min_dist_m WHERE min_dist_m >= ? AND min_dist_m <= ? ORDER BY min_dist_m`, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []float64
	for rows.Next() {
		var v float64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if int(v/distBinM) == bin {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

// distributionOfBins is distribution for all overflights of the database, whose distances are counted
// in bins of distBinM. ok is false if the index does not hold the same overflights (a time that is
// missing or in the future); then they have to be read one by one.
func distributionOfBins(tx *sql.Tx, bins []int, size float64, widths []float64, fields int) (r Distribution, ok bool, err error) {
	r.Counts = []int{}
	total, last := 0, -1
	for b, n := range bins {
		if total += n; n > 0 {
			last = b
		}
	}
	if total == 0 {
		return r, true, nil
	}
	// A value rounds to a bin; the small margin holds all that can.
	limits := func(b int) (lo, hi float64) {
		return float64(b) * distBinM * (1 - 1e-12), float64(b+1) * distBinM * (1 + 1e-12)
	}
	read := map[int][]float64{}
	exact := func(b int) ([]float64, error) {
		if v, done := read[b]; done {
			return v, nil
		}
		lo, hi := limits(b)
		v, err := indexedDists(tx, b, lo, hi)
		read[b] = v
		ok = ok && len(v) == bins[b]
		return v, err
	}
	ok = true
	top, err := exact(last)
	if err != nil || !ok {
		return r, false, err
	}
	w, n, open := fieldWidth(top[len(top)-1], size, widths, fields)
	r.Width, r.Counts, r.Open = w*size, make([]int, n), open
	add := func(x float64, k int) {
		i := fieldOf(x, size, w)
		if i >= n {
			i = n - 1
		}
		r.Counts[i] += k
	}
	// The values in the middle, by their place in the sorted order.
	places := [2]int{(total - 1) / 2, total / 2}
	var mid [2]float64
	before := 0
	for b, k := range bins {
		if k == 0 {
			continue
		}
		for m, p := range places {
			if p >= before && p < before+k {
				v, err := exact(b)
				if err != nil || !ok {
					return r, false, err
				}
				mid[m] = v[p-before]
			}
		}
		before += k
		lo, hi := limits(b)
		if fieldOf(lo, size, w) == fieldOf(hi, size, w) || fieldOf(lo, size, w) >= n-1 {
			add(lo, k)
			continue
		}
		v, err := exact(b)
		if err != nil || !ok {
			return r, false, err
		}
		for _, x := range v {
			add(x, 1)
		}
	}
	m := mid[1]
	if total%2 == 0 {
		m = (mid[1] + mid[0]) / 2
	}
	r.Median = &m
	return r, true, nil
}
