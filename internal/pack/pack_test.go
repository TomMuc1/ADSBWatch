package pack

import (
	"bytes"
	"errors"
	"math"
	"testing"
)

func ip(v int64) *int64     { return &v }
func fp(v float64) *float64 { return &v }

func TestFrame(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte("a"), bytes.Repeat([]byte("track "), 5000)} {
		b := Seal(7, raw)
		v, got, err := Open(b)
		if err != nil || v != 7 || !bytes.Equal(got, raw) {
			t.Fatalf("Open = %d, %d bytes, %v; want 7, %d bytes", v, len(got), err, len(raw))
		}
		for i := 1; i < len(b); i++ { // byte 0 is the version, for the caller to check
			c := append([]byte(nil), b...)
			c[i] ^= 0x10
			if _, _, err := Open(c); !errors.Is(err, ErrDamaged) {
				t.Fatalf("byte %d of %d changed: %v, want ErrDamaged", i, len(b), err)
			}
		}
		for _, n := range []int{0, 1, 4, 5, len(b) - 1} {
			if _, _, err := Open(b[:n]); !errors.Is(err, ErrDamaged) {
				t.Fatalf("cut to %d bytes: %v, want ErrDamaged", n, err)
			}
		}
	}
}

func TestColumns(t *testing.T) {
	ints := [][]*int64{
		{},
		{nil, nil},
		{ip(0)},
		{ip(100), nil, ip(-25), ip(3000), nil},
		{nil, ip(100), ip(101)}, // not a multiple of the unit
		{ip(math.MaxInt64), ip(math.MinInt64), nil, ip(math.MaxInt64)},
	}
	floats := [][]*float64{
		{},
		{nil},
		{fp(0), fp(0.1), nil, fp(-31.7)},
		{fp(12.34), nil, fp(0.1)},   // second grid
		{fp(math.Pi), nil, fp(0.1)}, // no grid
		{fp(math.Copysign(0, -1))},  // the sign of 0 stays
		{fp(math.NaN()), fp(math.Inf(1)), fp(1e300), fp(math.SmallestNonzeroFloat64)},
	}
	texts := [][]string{{}, {""}, {"a", "a", "", "", "Überflug", "a"}}
	w := &Writer{}
	for _, v := range ints {
		w.Ints(v, 25)
	}
	for _, v := range floats {
		w.Floats(v, 10, 100)
	}
	for _, v := range texts {
		w.Strings(v)
	}
	r := NewReader(w.Bytes())
	for i, v := range ints {
		for j, p := range r.Ints(len(v)) {
			if (p == nil) != (v[j] == nil) || (p != nil && *p != *v[j]) {
				t.Errorf("ints %d value %d differs", i, j)
			}
		}
	}
	for i, v := range floats {
		for j, p := range r.Floats(len(v)) {
			if (p == nil) != (v[j] == nil) || (p != nil && math.Float64bits(*p) != math.Float64bits(*v[j])) {
				t.Errorf("floats %d value %d differs", i, j)
			}
		}
	}
	for i, v := range texts {
		for j, s := range r.Strings(len(v)) {
			if s != v[j] {
				t.Errorf("texts %d value %d = %q, want %q", i, j, s, v[j])
			}
		}
	}
	if err := r.Close(); err != nil {
		t.Error(err)
	}
}

// Content that passes the checksum but makes no sense must end in an error, not in a panic
// or a huge reservation of memory.
func TestReaderDamage(t *testing.T) {
	w := &Writer{}
	w.Uint(1 << 60)
	r := NewReader(w.Bytes())
	if n := r.Count(); n != 0 || r.Close() == nil {
		t.Errorf("Count = %d without an error", n)
	}
	for _, b := range [][]byte{nil, {9}, {0, 0, 0}, {1, 0, 1}, {0xff, 0xff, 0xff}, {3, 200, 1}} {
		for name, read := range map[string]func(r *Reader){
			"ints":   func(r *Reader) { r.Ints(3) },
			"floats": func(r *Reader) { r.Floats(3) },
			"texts":  func(r *Reader) { r.Strings(3) },
		} {
			r := NewReader(b)
			read(r)
			if r.Close() == nil {
				t.Errorf("%s from % x: no error", name, b)
			}
		}
	}
	r = NewReader([]byte{1, 2})
	r.Uint()
	if r.Close() == nil {
		t.Error("left over bytes: no error")
	}
}
