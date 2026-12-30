// Package figures is the counting core of version 2 (SPEC 3, 8): the stored quantities of
// one period of the grid (Block) and the constants of grid and retention. Only sums, counts,
// minimum/maximum and sets of aircraft are kept, never finished means or percentages.
// All times are UTC seconds.
package figures

import (
	"math"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/metrics"
)

// Grid and retention, the only place they are defined (SPEC 3, 8).
const (
	Hour   int64 = 3600 // span of a row of q60 / q60_ac, kept forever
	Minute int64 = 60   // span of a row of q1
	// KeepMinutes is how long the rows of q1 are kept.
	KeepMinutes = 31 * 24 * time.Hour

	BinM    = 5000  // width of a distance bin of hist, m
	DirBinM = 10000 // width of a distance bin of dir_hist, m (coarser: size, SPEC 8)
	Sectors = metrics.Sectors
)

// Group is the best kind of position an aircraft had in a period.
type Group uint8

const (
	NoPos Group = iota // heard, no position counted (also TIS-B only)
	MLAT               // at least one MLAT position, no ADS-B position
	ADSB               // at least one ADS-B position
)

// Bin returns the distance bin of hist for a distance in m.
func Bin(m float64) int { return int(m / BinM) }

// DirDistBin returns the distance bin of dir_hist for a distance in m.
func DirDistBin(m float64) int { return int(m / DirBinM) }

// DirBin returns the key of dir_hist for a direction sector and a distance bin (DirDistBin).
func DirBin(sector, bin int) uint32 { return uint32(sector)<<16 | uint32(bin)&0xffff }

// SplitDirBin is the inverse of DirBin.
func SplitDirBin(k uint32) (sector, bin int) { return int(k >> 16), int(k & 0xffff) }

// NumHexIDs is the number of possible numbers of HexID: 24 bits and the flag for addresses that
// are not ICAO.
const NumHexIDs = 1 << 25

// HexID returns the number of an ICAO address of six hex digits, the hex of q60_ac.
// Addresses that are not ICAO ("~" in front, readsb) get bit 24 set.
func HexID(hex string) (uint32, bool) {
	var flag uint32
	if strings.HasPrefix(hex, "~") {
		flag, hex = 1<<24, hex[1:]
	}
	if len(hex) != 6 {
		return 0, false
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v) | flag, true
}

// HexString is the inverse of HexID: six lower-case hex digits, "~" in front without an ICAO
// address.
func HexString(id uint32) string {
	s := strconv.FormatUint(uint64(id&0xffffff), 16)
	s = strings.Repeat("0", 6-len(s)) + s
	if id&(1<<24) != 0 {
		return "~" + s
	}
	return s
}

// Val is one measured value over a period: sum and number of the samples, smallest and
// largest. N == 0 means no value.
type Val struct {
	Sum      float64
	N        int64
	Min, Max float32
}

// Take adds one sample.
func (v *Val) Take(x float64) {
	f := float32(x)
	if v.N == 0 || f < v.Min {
		v.Min = f
	}
	if v.N == 0 || f > v.Max {
		v.Max = f
	}
	v.Sum += x
	v.N++
}

// Add merges another value into v.
func (v *Val) Add(o Val) {
	if o.N == 0 {
		return
	}
	if v.N == 0 || o.Min < v.Min {
		v.Min = o.Min
	}
	if v.N == 0 || o.Max > v.Max {
		v.Max = o.Max
	}
	v.Sum += o.Sum
	v.N += o.N
}

// Ac holds the figures of one aircraft in a period (q60_ac). In rows converted from the old
// data (Block.Old) only Grp is known; the others are then zero or NaN and must not be used.
type Ac struct {
	Grp              Group
	Messages         int64
	PosADSB, PosMLAT int64
	MaxDistM         float64 // NaN = no distance
	First, Last      int64   // first and last time seen, UTC seconds
}

// NewAc returns the figures of an aircraft that has not been seen yet.
func NewAc() *Ac {
	return &Ac{MaxDistM: math.NaN()}
}

// Add merges the figures of the same aircraft from another period or source.
func (a *Ac) Add(o *Ac) {
	if o.Grp > a.Grp {
		a.Grp = o.Grp
	}
	a.Messages += o.Messages
	a.PosADSB += o.PosADSB
	a.PosMLAT += o.PosMLAT
	a.MaxDistM = maxNaN(a.MaxDistM, o.MaxDistM)
	if a.First == 0 || (o.First != 0 && o.First < a.First) {
		a.First = o.First
	}
	if o.Last > a.Last {
		a.Last = o.Last
	}
}

func maxNaN(a, b float64) float64 {
	if math.IsNaN(a) || b > a {
		return b
	}
	return a
}

// Block is one period of the grid (60 min or 1 min; converted old days span a whole day)
// with all quantities of SPEC 8. Blocks of the same or of different periods can
// be added (Add).
type Block struct {
	TS   int64 // start, UTC seconds
	Span int64 // length in seconds: Hour, Minute or, for converted old days, the day
	Old  bool  // converted from the data of version 1.x

	// Mask has one bit per minute of the period with messages. Minutes counts minutes of
	// added blocks of other periods, whose bits cannot be placed in Mask.
	Mask       Mask
	ExtraMin   int64
	Messages   int64
	PosADSB    int64
	PosMLAT    int64
	Hist       map[int]int64    // ADS-B positions with a checked distance by Bin
	RangeMaxM  float64          // largest of those distances, NaN = none
	RangeMaxTS int64            // its time, UTC seconds
	DirHist    map[uint32]int64 // by DirBin; only q60, nil in old rows
	SingleMsg  int64            // sightings ended in the period with exactly one message (only q60)
	SinglePos  int64            // ... with exactly one position (only q60)
	Vals       [metrics.NumKeys]Val
	Ac         map[uint32]*Ac // by hex number (see HexID); only q60
}

// NewBlock returns an empty block for the period starting at ts.
func NewBlock(ts, span int64) *Block {
	return &Block{TS: ts, Span: span, Mask: NewMask(span), RangeMaxM: math.NaN(),
		Hist: map[int]int64{}, DirHist: map[uint32]int64{}, Ac: map[uint32]*Ac{}}
}

// Start returns the start of the period of span seconds that contains t (UTC seconds).
func Start(t, span int64) int64 {
	s := t - t%span
	if t < 0 && t%span != 0 {
		s -= span
	}
	return s
}

// Minutes returns the number of minutes with messages.
func (b *Block) Minutes() int64 { return int64(b.Mask.Count()) + b.ExtraMin }

// SetMinute marks the minute containing t (UTC seconds) as one with messages.
func (b *Block) SetMinute(t int64) {
	if i := (t - b.TS) / Minute; t >= b.TS && i < b.Span/Minute {
		b.Mask.Set(int(i))
	}
}

// Range takes in one ADS-B position with a checked distance (m) and direction sector
// (-1 = unknown) at time t.
func (b *Block) Range(distM float64, sector int, t int64) {
	bin := Bin(distM)
	if b.Hist == nil {
		b.Hist = map[int]int64{}
	}
	b.Hist[bin]++
	if sector >= 0 && b.DirHist != nil {
		b.DirHist[DirBin(sector, DirDistBin(distM))]++
	}
	if math.IsNaN(b.RangeMaxM) || distM > b.RangeMaxM {
		b.RangeMaxM, b.RangeMaxTS = distM, t
	}
}

// Aircraft returns the figures of the aircraft hex, creating them on first use.
func (b *Block) Aircraft(hex uint32) *Ac {
	if b.Ac == nil {
		b.Ac = map[uint32]*Ac{}
	}
	a := b.Ac[hex]
	if a == nil {
		a = NewAc()
		b.Ac[hex] = a
	}
	return a
}

// Add merges o into b: sums are added, minimum and maximum taken, sets of aircraft united.
// Blocks of the same period unite their minute bits; otherwise the result covers both
// periods and keeps the minutes of o as a count.
func (b *Block) Add(o *Block) {
	same := b.TS == o.TS && b.Span == o.Span
	if same {
		b.Mask.Or(o.Mask)
		b.ExtraMin += o.ExtraMin
	} else {
		b.ExtraMin += o.Minutes()
		end := b.TS + b.Span
		if e := o.TS + o.Span; e > end {
			end = e
		}
		if o.TS < b.TS {
			b.TS = o.TS
		}
		b.Span = end - b.TS
	}
	b.Old = b.Old || o.Old
	b.Messages += o.Messages
	b.PosADSB += o.PosADSB
	b.PosMLAT += o.PosMLAT
	if len(o.Hist) > 0 && b.Hist == nil {
		b.Hist = map[int]int64{}
	}
	for k, n := range o.Hist {
		b.Hist[k] += n
	}
	if !math.IsNaN(o.RangeMaxM) && (math.IsNaN(b.RangeMaxM) || o.RangeMaxM > b.RangeMaxM) {
		b.RangeMaxM, b.RangeMaxTS = o.RangeMaxM, o.RangeMaxTS
	}
	if len(o.DirHist) > 0 && b.DirHist == nil {
		b.DirHist = map[uint32]int64{}
	}
	for k, n := range o.DirHist {
		b.DirHist[k] += n
	}
	b.SingleMsg += o.SingleMsg
	b.SinglePos += o.SinglePos
	for i := range b.Vals {
		b.Vals[i].Add(o.Vals[i])
	}
	for h, a := range o.Ac {
		if have := b.Ac[h]; have != nil {
			have.Add(a)
			continue
		}
		c := *a
		if b.Ac == nil {
			b.Ac = map[uint32]*Ac{}
		}
		b.Ac[h] = &c
	}
}

// Clone returns a deep copy of b.
func (b *Block) Clone() *Block {
	c := *b
	c.Mask = append(Mask(nil), b.Mask...)
	c.Hist, c.DirHist, c.Ac = nil, nil, nil
	if b.Hist != nil {
		c.Hist = make(map[int]int64, len(b.Hist))
		for k, v := range b.Hist {
			c.Hist[k] = v
		}
	}
	if b.DirHist != nil {
		c.DirHist = make(map[uint32]int64, len(b.DirHist))
		for k, v := range b.DirHist {
			c.DirHist[k] = v
		}
	}
	if b.Ac != nil {
		c.Ac = make(map[uint32]*Ac, len(b.Ac))
		for k, v := range b.Ac {
			a := *v
			c.Ac[k] = &a
		}
	}
	return &c
}

// Mask is a set of minutes, one bit per minute of a period.
type Mask []uint64

// NewMask returns an empty mask for a period of span seconds.
func NewMask(span int64) Mask { return make(Mask, (span/Minute+63)/64) }

// Set marks minute i.
func (m Mask) Set(i int) {
	if i >= 0 && i/64 < len(m) {
		m[i/64] |= 1 << uint(i%64)
	}
}

// Has reports whether minute i is marked.
func (m Mask) Has(i int) bool { return i >= 0 && i/64 < len(m) && m[i/64]&(1<<uint(i%64)) != 0 }

// Count returns the number of marked minutes.
func (m Mask) Count() int {
	n := 0
	for _, w := range m {
		n += bits.OnesCount64(w)
	}
	return n
}

// Or marks the minutes of o as well (both of the same period).
func (m *Mask) Or(o Mask) {
	for len(*m) < len(o) {
		*m = append(*m, 0)
	}
	for i, w := range o {
		(*m)[i] |= w
	}
}
