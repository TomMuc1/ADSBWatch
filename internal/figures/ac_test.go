package figures

import (
	"encoding/hex"
	"math"
	"math/rand"
	"testing"
)

func sameAc(a, b *Ac) bool {
	x, y := *a, *b
	if math.IsNaN(x.MaxDistM) != math.IsNaN(y.MaxDistM) {
		return false
	}
	x.MaxDistM, y.MaxDistM = 0, 0
	return x == y && (math.IsNaN(a.MaxDistM) || math.Round(a.MaxDistM) == b.MaxDistM)
}

func TestAircraftBlock(t *testing.T) {
	const ts = 1_800_000_000
	r := rand.New(rand.NewSource(1))
	for _, n := range []int{1, 2, 500} {
		ac := map[uint32]*Ac{}
		for i := 0; i < n; i++ {
			a := NewAc()
			a.Grp, a.Messages = Group(r.Intn(3)), r.Int63n(5000)
			a.PosADSB, a.PosMLAT = r.Int63n(900), r.Int63n(90)
			if r.Intn(3) > 0 { // also a distance of 0, which is not "none"
				a.MaxDistM = r.Float64() * 400_000 * float64(r.Intn(4))
			}
			if r.Intn(5) > 0 { // also before the hour (clock set back)
				a.First = ts - 5 + r.Int63n(3600)
				a.Last = a.First + r.Int63n(900)
			}
			ac[uint32(r.Intn(1<<25))] = a
		}
		b := EncodeAc(ac, ts, false)
		got, err := DecodeAc(b, ts)
		if err != nil || len(got) != len(ac) {
			t.Fatal(len(got), len(ac), err)
		}
		for h, a := range ac {
			if g := got[h]; g == nil || !sameAc(a, g) {
				t.Fatalf("%x: %+v, want %+v", h, g, a)
			}
		}
		// Rows of 1.x: only the group, nothing invented.
		groups, err := DecodeAc(EncodeAc(ac, ts, true), ts)
		if err != nil || len(groups) != len(ac) {
			t.Fatal(len(groups), err)
		}
		for h, a := range ac {
			want := NewAc()
			want.Grp = a.Grp
			if !sameAc(want, groups[h]) {
				t.Fatalf("%x: %+v, want only group %d", h, groups[h], a.Grp)
			}
		}
		for _, block := range [][]byte{b, EncodeAc(ac, ts, true)} {
			hex, grp, err := DecodeAcGroups(block)
			if err != nil || len(hex) != len(ac) {
				t.Fatal(len(hex), err)
			}
			for i, h := range hex {
				if i > 0 && h <= hex[i-1] || ac[h] == nil || ac[h].Grp != grp[i] {
					t.Fatalf("%x at %d: group %d", h, i, grp[i])
				}
			}
		}
	}
	if EncodeAc(nil, ts, false) != nil {
		t.Fatal("a block without aircraft")
	}
}

func TestAircraftBlockDamaged(t *testing.T) {
	ac := map[uint32]*Ac{0x3c6444: NewAc()}
	b := EncodeAc(ac, 0, false)
	flipped := append([]byte(nil), b...)
	flipped[len(flipped)-1] ^= 1
	version := append([]byte(nil), b...)
	version[0] = 9
	for name, x := range map[string][]byte{"flipped": flipped, "version": version, "cut": b[:len(b)-1], "empty": nil} {
		if _, err := DecodeAc(x, 0); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, _, err := DecodeAcGroups(x); err == nil {
			t.Errorf("%s: no error for the groups", name)
		}
	}
}

// A block written by tools/screenshots/figs.py (ac_block) reads as one of EncodeAc.
func TestAircraftBlockOfPython(t *testing.T) {
	b, err := hex.DecodeString("011cbd7b9263606e6cf8c078f804e38f337d6c8c4c0c7c2fd899180218d81818181819193f34f233338870cdb3f8c2cb0000")
	if err != nil {
		t.Fatal(err)
	}
	const ts = 1_800_000_000
	got, err := DecodeAc(b, ts)
	if err != nil || len(got) != 3 {
		t.Fatal(len(got), err)
	}
	for h, want := range map[uint32]Ac{
		0x3c0001:  {MLAT, 7, 0, 3, math.NaN(), ts, ts + 3599},
		0x3c6444:  {ADSB, 500, 40, 0, 123_000, ts + 10, ts + 900},
		0x1000abc: {NoPos, 1, 0, 0, math.NaN(), ts + 5, ts + 5},
	} {
		if g := got[h]; g == nil || !sameAc(&want, g) {
			t.Errorf("%x: %+v, want %+v", h, g, want)
		}
	}
}
