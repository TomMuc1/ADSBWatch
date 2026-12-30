package figures

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"

	"adsbwatch/internal/metrics"
	"adsbwatch/internal/pack"
)

// The stored forms of the blobs of q60 and q1. Numbers are unsigned varints; floats little
// endian float32. Only occupied bins are stored, in ascending order.

var errShort = errors.New("figures: blob too short")

// EncodeHist returns hist as (bin, count) pairs.
func EncodeHist(h map[int]int64) []byte {
	if len(h) == 0 {
		return nil
	}
	keys := make([]int, 0, len(h))
	for k, n := range h {
		if n != 0 && k >= 0 {
			keys = append(keys, k)
		}
	}
	sort.Ints(keys)
	b := make([]byte, 0, len(keys)*4)
	for _, k := range keys {
		b = binary.AppendUvarint(b, uint64(k))
		b = binary.AppendUvarint(b, uint64(h[k]))
	}
	return b
}

// DecodeHist reads the form of EncodeHist.
func DecodeHist(b []byte) (map[int]int64, error) {
	h := map[int]int64{}
	for len(b) > 0 {
		k, n1 := binary.Uvarint(b)
		if n1 <= 0 {
			return h, errShort
		}
		c, n2 := binary.Uvarint(b[n1:])
		if n2 <= 0 {
			return h, errShort
		}
		h[int(k)] += int64(c)
		b = b[n1+n2:]
	}
	return h, nil
}

// EncodeDirHist returns dir_hist as (sector, bin, count) triples.
func EncodeDirHist(h map[uint32]int64) []byte {
	if len(h) == 0 {
		return nil
	}
	keys := make([]uint32, 0, len(h))
	for k, n := range h {
		if n != 0 {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	b := make([]byte, 0, len(keys)*5)
	for _, k := range keys {
		s, bin := SplitDirBin(k)
		b = append(b, byte(s))
		b = binary.AppendUvarint(b, uint64(bin))
		b = binary.AppendUvarint(b, uint64(h[k]))
	}
	return b
}

// DecodeDirHist reads the form of EncodeDirHist.
func DecodeDirHist(b []byte) (map[uint32]int64, error) {
	h := make(map[uint32]int64, len(b)/3) // a sector, a bin and a count take three bytes at least
	err := EachDirHist(b, func(k uint32, n int64) { h[k] += n })
	return h, err
}

// EachDirHist calls fn for every key (DirBin) and count of the form of EncodeDirHist.
func EachDirHist(b []byte, fn func(k uint32, n int64)) error {
	for len(b) > 0 {
		s := int(b[0])
		bin, n1 := binary.Uvarint(b[1:])
		if n1 <= 0 {
			return errShort
		}
		c, n2 := binary.Uvarint(b[1+n1:])
		if n2 <= 0 {
			return errShort
		}
		fn(DirBin(s, int(bin)), int64(c))
		b = b[1+n1+n2:]
	}
	return nil
}

// EncodeVals returns per key of metrics.Key (in their order): the number of samples and,
// if it is not 0, sum, minimum and maximum. Keys after the last one with a value are left out.
func EncodeVals(v *[metrics.NumKeys]Val) []byte {
	last := -1
	for i := range v {
		if v[i].N > 0 {
			last = i
		}
	}
	if last < 0 {
		return nil
	}
	b := make([]byte, 0, (last+1)*13)
	for i := 0; i <= last; i++ {
		x := v[i]
		b = binary.AppendUvarint(b, uint64(x.N))
		if x.N == 0 {
			continue
		}
		for _, f := range [3]float32{float32(x.Sum), x.Min, x.Max} {
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
		}
	}
	return b
}

// DecodeVals reads the form of EncodeVals. Keys of a newer version beyond NumKeys are ignored.
func DecodeVals(b []byte) ([metrics.NumKeys]Val, error) {
	var v [metrics.NumKeys]Val
	for i := 0; len(b) > 0; i++ {
		n, k := binary.Uvarint(b)
		if k <= 0 {
			return v, errShort
		}
		b = b[k:]
		if n == 0 {
			continue
		}
		if len(b) < 12 {
			return v, errShort
		}
		if i < metrics.NumKeys {
			v[i] = Val{
				N:   int64(n),
				Sum: float64(math.Float32frombits(binary.LittleEndian.Uint32(b))),
				Min: math.Float32frombits(binary.LittleEndian.Uint32(b[4:])),
				Max: math.Float32frombits(binary.LittleEndian.Uint32(b[8:])),
			}
		}
		b = b[12:]
	}
	return v, nil
}

// EncodeMask returns the minute bits, minute 0 in the lowest bit of the first byte. Trailing
// zero bytes are left out.
func EncodeMask(m Mask) []byte {
	b := make([]byte, 0, len(m)*8)
	for _, w := range m {
		b = binary.LittleEndian.AppendUint64(b, w)
	}
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// DecodeMask reads the form of EncodeMask for a period of span seconds.
func DecodeMask(b []byte, span int64) Mask {
	m := NewMask(span)
	for i, c := range b {
		if i/8 >= len(m) {
			m = append(m, 0)
		}
		m[i/8] |= uint64(c) << (uint(i%8) * 8)
	}
	return m
}

// The aircraft of an hour or day in one block (package pack), by hex, column after column.
const (
	acVersion = 1
	acFull    = 0 // all values
	acGroups  = 1 // only the group is known (rows of 1.x) or wanted (days)
)

// EncodeAc packs the aircraft of the period starting at ts, nil for none; groups: only their
// groups. The largest distance is rounded to whole metres, everything else is exact.
func EncodeAc(ac map[uint32]*Ac, ts int64, groups bool) []byte {
	if len(ac) == 0 {
		return nil
	}
	hex := make([]uint32, 0, len(ac))
	for h := range ac {
		hex = append(hex, h)
	}
	sort.Slice(hex, func(i, j int) bool { return hex[i] < hex[j] })
	w := &pack.Writer{}
	if groups {
		w.Uint(acGroups)
	} else {
		w.Uint(acFull)
	}
	w.Uint(uint64(len(hex)))
	prev := uint32(0)
	for _, h := range hex {
		w.Uint(uint64(h - prev))
		prev = h
	}
	column := func(f func(a *Ac)) {
		for _, h := range hex {
			f(ac[h])
		}
	}
	column(func(a *Ac) { w.Uint(uint64(a.Grp)) })
	if !groups {
		column(func(a *Ac) { w.Int(a.Messages) })
		column(func(a *Ac) { w.Int(a.PosADSB) })
		column(func(a *Ac) { w.Int(a.PosMLAT) })
		w.Runs(len(hex), func(i int) bool { return math.IsNaN(ac[hex[i]].MaxDistM) })
		column(func(a *Ac) {
			if !math.IsNaN(a.MaxDistM) {
				w.Int(int64(math.Round(a.MaxDistM)))
			}
		})
		w.Runs(len(hex), func(i int) bool { return ac[hex[i]].First == 0 })
		column(func(a *Ac) {
			if a.First != 0 {
				w.Int(a.First - ts)
			}
		})
		column(func(a *Ac) {
			if a.First != 0 {
				w.Int(a.Last - a.First)
			}
		})
	}
	return pack.Seal(acVersion, w.Bytes())
}

// acHead reads the part of a block that all forms have; r stands at the values.
func acHead(b []byte) (r *pack.Reader, form uint64, hex []uint32, grp []Group, err error) {
	version, raw, err := pack.Open(b)
	if err != nil {
		return nil, 0, nil, nil, err
	}
	r = pack.NewReader(raw)
	form = r.Uint()
	if version != acVersion || form > acGroups {
		return nil, 0, nil, nil, fmt.Errorf("aircraft block: unknown version %d.%d", version, form)
	}
	n := r.Count()
	hex, grp = make([]uint32, n), make([]Group, n)
	prev := uint64(0)
	for i := range hex {
		prev += r.Uint()
		hex[i] = uint32(prev)
	}
	for i := range grp {
		grp[i] = Group(r.Uint())
	}
	return r, form, hex, grp, nil
}

// DecodeAcGroups reads only the addresses (ascending) and groups of a block of EncodeAc.
func DecodeAcGroups(b []byte) ([]uint32, []Group, error) {
	r, form, hex, grp, err := acHead(b)
	if err == nil && form == acGroups {
		err = r.Close()
	}
	return hex, grp, err
}

// DecodeAc reads a block of EncodeAc of the period starting at ts. Values that are not known
// stay as in NewAc.
func DecodeAc(b []byte, ts int64) (map[uint32]*Ac, error) {
	r, form, hex, grp, err := acHead(b)
	if err != nil {
		return nil, err
	}
	n := len(hex)
	list := make([]Ac, n)
	for i := range list {
		list[i] = Ac{Grp: grp[i], MaxDistM: math.NaN()}
	}
	if form == acFull {
		for i := range list {
			list[i].Messages = r.Int()
		}
		for i := range list {
			list[i].PosADSB = r.Int()
		}
		for i := range list {
			list[i].PosMLAT = r.Int()
		}
		for i, none := range r.Runs(n) {
			if !none {
				list[i].MaxDistM = float64(r.Int())
			}
		}
		none := r.Runs(n)
		for i := range list {
			if !none[i] {
				list[i].First = ts + r.Int()
			}
		}
		for i := range list {
			if !none[i] {
				list[i].Last = list[i].First + r.Int()
			}
		}
	}
	if err := r.Close(); err != nil {
		return nil, err
	}
	ac := make(map[uint32]*Ac, n)
	for i, h := range hex {
		ac[h] = &list[i]
	}
	return ac, nil
}
