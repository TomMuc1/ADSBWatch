package store

import "math/bits"

// An adaptive binary range coder (as in LZMA) for the dense tracks. The same model runs in both
// directions: bit writes b when encoding and returns the one read when decoding.

// prob is what is known about a context: the chance of a 0 in 1/65536 and the number of bits seen,
// which sets how fast it learns.
type prob struct{ p, n uint16 }

const (
	probMin  = 64    // no bit is ever certain
	trimZero = 4     // finish leaves out up to this many zeros at the end
	neutral  = 32768 // chance of a context nothing is known about
	rngMin   = 1 << 24
)

// rates by the number of bits seen: first fast, then slow.
var rates = [...]uint8{4, 4, 4, 4, 4, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 6}

type rcoder struct {
	ctx         []prob
	dec         bool
	b           []byte
	low         uint64
	rng, code   uint32
	pos         int         // bytes read
	cache, pend int         // last byte and the 0xFF after it, held back for a carry
	seen        [][2]uint32 // bits by context, for tools/trackprior only
}

func newEncoder(ctx []prob) *rcoder {
	return &rcoder{ctx: ctx, rng: 1<<32 - 1, cache: -1}
}

func newDecoder(ctx []prob, b []byte) *rcoder {
	c := &rcoder{ctx: ctx, rng: 1<<32 - 1, dec: true, b: b}
	for i := 0; i < 4; i++ {
		c.code = c.code<<8 | c.next()
	}
	return c
}

func (c *rcoder) next() uint32 {
	c.pos++
	if c.pos <= len(c.b) {
		return uint32(c.b[c.pos-1])
	}
	return 0
}

// overrun reports that more was read than can have been written: the data is damaged.
func (c *rcoder) overrun() bool { return c.dec && c.pos > len(c.b)+trimZero }

func (c *rcoder) shift() {
	if c.low < 0xFF000000 || c.low>>32 != 0 {
		carry := byte(c.low >> 32)
		if c.cache >= 0 {
			c.b = append(c.b, byte(c.cache)+carry)
		}
		for ; c.pend > 0; c.pend-- {
			c.b = append(c.b, 0xFF+carry)
		}
		c.cache = int(byte(c.low >> 24))
	} else {
		c.pend++
	}
	c.low = uint64(uint32(c.low) << 8)
}

func (c *rcoder) widen() {
	for c.rng < rngMin {
		c.rng <<= 8
		if c.dec {
			c.code = c.code<<8 | c.next()
		} else {
			c.shift()
		}
	}
}

func (c *rcoder) bit(ctx int, b bool) bool {
	x := &c.ctx[ctx]
	bound := (c.rng >> 16) * uint32(x.p)
	if c.dec {
		b = c.code >= bound
	}
	if c.seen != nil {
		c.seen[ctx][b2i(b)]++
	}
	r := rates[x.n]
	if int(x.n) < len(rates)-1 {
		x.n++
	}
	if b {
		if c.dec {
			c.code -= bound
		} else {
			c.low += uint64(bound)
		}
		c.rng -= bound
		if x.p -= x.p >> r; x.p < probMin {
			x.p = probMin
		}
	} else {
		c.rng = bound
		if x.p += (65535 - x.p) >> r; x.p > 65536-probMin {
			x.p = 65536 - probMin
		}
	}
	if c.rng < rngMin {
		c.widen()
	}
	return b
}

// raw codes the lowest n bits of v without a context.
func (c *rcoder) raw(v uint64, n int) uint64 {
	var out uint64
	for i := n - 1; i >= 0; i-- {
		c.rng >>= 1
		b := v>>uint(i)&1 != 0
		if c.dec {
			if b = c.code >= c.rng; b {
				c.code -= c.rng
			}
		} else if b {
			c.low += uint64(c.rng)
		}
		out = out<<1 | uint64(b2i(b))
		c.widen()
	}
	return out
}

// Contexts used by uint and int from the first one on: the length of the number in unary, for each
// length the bits after the first, for int also the sign.
const (
	lenCtx  = 24
	uintCtx = lenCtx + lenCtx*8
	intCtx  = uintCtx + 1
)

// uint codes v: its length in bits, then the three bits after the first with contexts, the rest raw.
func (c *rcoder) uint(ctx int, v uint64) uint64 {
	l := bits.Len64(v)
	k := 0
	for k < lenCtx-1 && c.bit(ctx+k, k < l) {
		k++
	}
	group := k
	if k == lenCtx-1 { // long: length in full
		k = int(c.raw(uint64(l), 7))
	}
	if k < 2 {
		return uint64(k)
	}
	out, node := uint64(1), 1
	i := k - 2
	for ; i >= 0 && node < 8; i-- {
		b := b2i(c.bit(ctx+lenCtx+group*8+node, v>>uint(i)&1 != 0))
		out, node = out<<1|uint64(b), node<<1|b
	}
	if i >= 0 {
		out = out<<uint(i+1) | c.raw(v, i+1)
	}
	return out
}

func (c *rcoder) int(ctx int, v int64) int64 {
	u := uint64(v)
	if v < 0 {
		u = -u
	}
	if u = c.uint(ctx+1, u); u != 0 && c.bit(ctx, v < 0) {
		u = -u
	}
	return int64(u)
}

// finish ends the encoding with as few bytes as possible (missing ones read as 0).
func (c *rcoder) finish() []byte {
	hi := c.low + uint64(c.rng) - 1
	for n := uint(32); n > 0; n -= 4 { // the value with the most zero bits at the end
		if v := hi &^ (1<<n - 1); v >= c.low {
			c.low = v
			break
		}
	}
	for i := 0; i < 5; i++ {
		c.shift()
	}
	b := c.b
	for i := 0; i < trimZero && len(b) > 0 && b[len(b)-1] == 0; i++ {
		b = b[:len(b)-1]
	}
	return b
}

// close reports whether everything written was read and nothing else.
func (c *rcoder) close() bool { return c.pos >= len(c.b) && !c.overrun() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
