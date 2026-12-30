// Package pack holds the common form of the packed blocks in the databases (SPEC 8): a frame
// with version and checksum around the content, usually deflated columns of varints.
package pack

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"sync"
)

// ErrDamaged reports a block that cannot be read: wrong checksum, cut off or inconsistent.
var ErrDamaged = errors.New("pack: damaged block")

const (
	frameLen = 5 // version byte and CRC-32 of the rest
	level    = 6
)

// deflaters keeps the compressors: a new one takes several 100 kB.
var deflaters = sync.Pool{New: func() any {
	z, _ := flate.NewWriter(nil, level) // fails only for an invalid level
	return z
}}

// Seal deflates raw and puts the frame around it.
func Seal(version byte, raw []byte) []byte {
	var w bytes.Buffer
	w.Write(make([]byte, frameLen))
	z := deflaters.Get().(*flate.Writer)
	defer deflaters.Put(z)
	z.Reset(&w)
	z.Write(raw) // a bytes.Buffer takes everything
	z.Close()
	return seal(version, w.Bytes())
}

// Frame puts the frame around content that is packed already.
func Frame(version byte, content []byte) []byte {
	return seal(version, append(make([]byte, frameLen, frameLen+len(content)), content...))
}

// seal fills in the frame, for which b has room at its start.
func seal(version byte, b []byte) []byte {
	b[0] = version
	binary.LittleEndian.PutUint32(b[1:], crc32.ChecksumIEEE(b[frameLen:]))
	return b
}

// Open checks the frame and returns the version and the content of Seal.
func Open(b []byte) (version byte, raw []byte, err error) {
	version, content, err := Unframe(b)
	if err == nil {
		raw, err = Inflate(content)
	}
	if err != nil {
		return 0, nil, err
	}
	return version, raw, nil
}

// Unframe checks the frame and returns the version and what is in it, for Seal still deflated.
func Unframe(b []byte) (version byte, content []byte, err error) {
	if len(b) < frameLen || crc32.ChecksumIEEE(b[frameLen:]) != binary.LittleEndian.Uint32(b[1:]) {
		return 0, nil, ErrDamaged
	}
	return b[0], b[frameLen:], nil
}

// Inflate unpacks the content of a frame of Seal.
func Inflate(content []byte) ([]byte, error) {
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(content)))
	if err != nil {
		return nil, ErrDamaged
	}
	return raw, nil
}

// Writer collects the content of a block. All forms are exact: what does not fit the short
// form of a column is stored in full.
type Writer struct{ b []byte }

// Bytes returns the content written so far.
func (w *Writer) Bytes() []byte { return w.b }

// Uint writes an unsigned varint.
func (w *Writer) Uint(v uint64) { w.b = binary.AppendUvarint(w.b, v) }

// Int writes a signed varint.
func (w *Writer) Int(v int64) { w.b = binary.AppendVarint(w.b, v) }

// Float writes the 8 bytes of v.
func (w *Writer) Float(v float64) {
	w.b = binary.LittleEndian.AppendUint64(w.b, math.Float64bits(v))
}

// Runs writes n flags as lengths of runs, the first one of false.
func (w *Writer) Runs(n int, flag func(i int) bool) {
	cur, run := false, uint64(0)
	for i := 0; i < n; i++ {
		if flag(i) != cur {
			w.Uint(run)
			cur, run = !cur, 0
		}
		run++
	}
	w.Uint(run)
}

// Ints writes a column with empty values as differences, in steps of unit if all values are
// multiples of it.
func (w *Writer) Ints(v []*int64, unit int64) {
	for _, p := range v {
		if p != nil && *p%unit != 0 {
			unit = 1
			break
		}
	}
	w.Runs(len(v), func(i int) bool { return v[i] == nil })
	w.Uint(uint64(unit))
	prev := int64(0)
	for _, p := range v {
		if p != nil {
			w.Int(*p/unit - prev)
			prev = *p / unit
		}
	}
}

// OnGrid returns v as a multiple of 1/grid; ok is false if that does not give back exactly v.
func OnGrid(v float64, grid int64) (q int64, ok bool) {
	q = int64(math.Round(v * float64(grid)))
	return q, math.Float64bits(FromGrid(q, grid)) == math.Float64bits(v)
}

// FromGrid is the reverse of OnGrid.
func FromGrid(q, grid int64) float64 { return float64(q) / float64(grid) }

// Floats writes a column with empty values on the first of the grids that fits all of them,
// else in full.
func (w *Writer) Floats(v []*float64, grids ...int64) {
	w.Runs(len(v), func(i int) bool { return v[i] == nil })
next:
	for _, g := range grids {
		q := make([]int64, 0, len(v))
		for _, p := range v {
			if p == nil {
				continue
			}
			x, ok := OnGrid(*p, g)
			if !ok {
				continue next
			}
			q = append(q, x)
		}
		w.Uint(uint64(g))
		prev := int64(0)
		for _, x := range q {
			w.Int(x - prev)
			prev = x
		}
		return
	}
	w.Uint(0)
	for _, p := range v {
		if p != nil {
			w.Float(*p)
		}
	}
}

// Strings writes a column of texts as runs of equal ones.
func (w *Writer) Strings(v []string) {
	for i := 0; i < len(v); {
		j := i + 1
		for j < len(v) && v[j] == v[i] {
			j++
		}
		w.Uint(uint64(j - i))
		w.Uint(uint64(len(v[i])))
		w.b = append(w.b, v[i]...)
		i = j
	}
}

// Reader reads the content of a block in the order it was written. After the first error all
// methods return zero values; Close tells whether everything was read well. The number of
// values per column (n) must have been checked with Count.
type Reader struct {
	b   []byte
	bad bool
}

// NewReader reads the content raw (see Open).
func NewReader(raw []byte) *Reader { return &Reader{b: raw} }

// Close returns ErrDamaged if something could not be read or is left over.
func (r *Reader) Close() error {
	if r.bad || len(r.b) > 0 {
		return ErrDamaged
	}
	return nil
}

// Rest returns everything not read yet.
func (r *Reader) Rest() []byte {
	b := r.b
	r.b = nil
	return b
}

func (r *Reader) fail() { r.b, r.bad = nil, true }

// Uint reads an unsigned varint.
func (r *Reader) Uint() uint64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

// Int reads a signed varint.
func (r *Reader) Int() int64 {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

// Float reads the 8 bytes of Writer.Float.
func (r *Reader) Float() float64 {
	if len(r.b) < 8 {
		r.fail()
		return 0
	}
	v := math.Float64frombits(binary.LittleEndian.Uint64(r.b))
	r.b = r.b[8:]
	return v
}

// Count reads the number of rows of a block. Each row takes at least one byte, so a larger
// number is damage (and must not reserve memory).
func (r *Reader) Count() int {
	n := r.Uint()
	if n > uint64(len(r.b)) {
		r.fail()
		return 0
	}
	return int(n)
}

// Runs reads n flags of Writer.Runs.
func (r *Reader) Runs(n int) []bool {
	out := make([]bool, n)
	cur := false
	for i := 0; ; cur = !cur {
		run := r.Uint()
		if r.bad || run > uint64(n-i) || (run == 0 && i > 0) {
			r.fail()
			return out
		}
		for ; run > 0; run-- {
			out[i] = cur
			i++
		}
		if i == n {
			return out
		}
	}
}

// Ints reads a column of Writer.Ints.
func (r *Reader) Ints(n int) []*int64 {
	null := r.Runs(n)
	unit := int64(r.Uint())
	out, vals := make([]*int64, n), make([]int64, n)
	prev := int64(0)
	for i := range out {
		if !null[i] {
			prev += r.Int()
			vals[i] = prev * unit
			out[i] = &vals[i]
		}
	}
	return out
}

// Floats reads a column of Writer.Floats.
func (r *Reader) Floats(n int) []*float64 {
	null := r.Runs(n)
	grid := int64(r.Uint())
	out, vals := make([]*float64, n), make([]float64, n)
	prev := int64(0)
	for i := range out {
		if null[i] {
			continue
		}
		if grid == 0 {
			vals[i] = r.Float()
		} else {
			prev += r.Int()
			vals[i] = FromGrid(prev, grid)
		}
		out[i] = &vals[i]
	}
	return out
}

// Strings reads a column of Writer.Strings.
func (r *Reader) Strings(n int) []string {
	out := make([]string, n)
	for i := 0; i < n; {
		run, l := r.Uint(), r.Uint()
		if r.bad || run == 0 || run > uint64(n-i) || l > uint64(len(r.b)) {
			r.fail()
			return out
		}
		s := string(r.b[:l])
		r.b = r.b[l:]
		for ; run > 0; run-- {
			out[i] = s
			i++
		}
	}
	return out
}
