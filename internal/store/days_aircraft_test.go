package store

import (
	"math/rand"
	"reflect"
	"testing"

	"adsbwatch/internal/figures"
)

// DayAircraft gives the same as counting row by row, for ranges inside, across and beyond the
// stored days: the best group and the first day in the range.
func TestDayAircraft(t *testing.T) {
	d := openFig(t)
	const day, t0 = int64(86400), int64(1_800_000_000)
	stored := map[int64]map[uint32]*figures.Ac{}
	for i := int64(0); i < 100; i++ { // 100 days, 300 aircraft over a wide span of addresses
		ac := map[uint32]*figures.Ac{}
		for k := int64(0); k < 60; k++ {
			a := figures.NewAc()
			a.Grp = figures.Group((i + k) % 3)
			ac[uint32((i*7+k*13)%300*50021+k%2<<24)] = a
		}
		stored[t0+i*day] = ac
		if _, err := d.SQL.Exec(`INSERT INTO qd_ac(day, data) VALUES (?, ?)`, t0+i*day, figures.EncodeAc(ac, t0+i*day, true)); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range [][2]int64{{t0, t0 + 100*day}, {t0 - 5*day, t0 + 200*day}, {t0 + 30*day, t0 + 60*day},
		{t0 + 90*day, t0 + 91*day}, {t0 + 500*day, t0 + 600*day}} {
		want := map[uint32]DayAc{}
		for dd := t0; dd < t0+100*day; dd += day {
			if dd < r[0] || dd >= r[1] {
				continue
			}
			for h, a := range stored[dd] {
				w, ok := want[h]
				if !ok {
					w = DayAc{Hex: h, Grp: a.Grp, First: dd}
				}
				if a.Grp > w.Grp {
					w.Grp = a.Grp
				}
				want[h] = w
			}
		}
		got, err := d.DayAircraft(r[0], r[1])
		if err != nil || len(got) != len(want) {
			t.Fatalf("%v: %d aircraft, %v; want %d", r, len(got), err, len(want))
		}
		for _, g := range got {
			if g != want[g.Hex] {
				t.Fatalf("%v: %+v, want %+v", r, g, want[g.Hex])
			}
		}
	}
}

// dayAircraftMap counts with a map, as DayAircraft did before.
func dayAircraftMap(d *DB, from, to int64) (out []DayAc, err error) {
	index := map[uint32]int{}
	err = eachAc(d.SQL, "qd_ac", "day", from, to, func(day int64, data []byte) error {
		hex, grp, err := figures.DecodeAcGroups(data)
		for i, h := range hex {
			k, known := index[h]
			if !known {
				index[h] = len(out)
				out = append(out, DayAc{h, grp[i], day})
			} else if grp[i] > out[k].Grp {
				out[k].Grp = grp[i]
			}
		}
		return err
	})
	return out, err
}

// The array gives the list a map gives, in the same order: random days, changing groups,
// neighbouring addresses, the first and last one, with and without the flag. A block with an
// address beyond them counts as damaged and is left out.
func TestDayAircraftSameAsMap(t *testing.T) {
	d := openFig(t)
	rnd := rand.New(rand.NewSource(5))
	const day, t0 = int64(86400), int64(1_800_000_000)
	put := func(i int64, ac map[uint32]*figures.Ac) {
		if _, err := d.SQL.Exec(`INSERT INTO qd_ac(day, data) VALUES (?, ?)`, t0+i*day, figures.EncodeAc(ac, t0+i*day, true)); err != nil {
			t.Fatal(err)
		}
	}
	for i := int64(0); i < 60; i++ {
		ac := map[uint32]*figures.Ac{}
		for _, h := range []uint32{0, 0xffffff, 1 << 24, figures.NumHexIDs - 1} {
			if rnd.Intn(3) == 0 {
				ac[h] = figures.NewAc()
			}
		}
		for k := 0; k < 400; k++ {
			h := uint32(0x3c0000 + rnd.Intn(2000))
			if rnd.Intn(2) == 0 {
				h = uint32(rnd.Intn(figures.NumHexIDs))
			}
			ac[h] = figures.NewAc()
		}
		for _, a := range ac {
			a.Grp = figures.Group(rnd.Intn(3))
		}
		put(i, ac)
	}
	want, err := dayAircraftMap(d, t0, t0+60*day)
	if err != nil {
		t.Fatal(err)
	}
	put(60, map[uint32]*figures.Ac{1: figures.NewAc(), figures.NumHexIDs: figures.NewAc()})
	got, err := d.DayAircraft(t0, t0+61*day)
	if err != nil || len(got) < 5000 || !reflect.DeepEqual(got, want) {
		t.Fatalf("%d aircraft, %v; with a map %d", len(got), err, len(want))
	}
}
