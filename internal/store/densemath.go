package store

import "math/bits"

// Sine, cosine, arc tangent and root in whole numbers. The dense form of a track stores what a
// value differs from its prediction, so every processor must predict the same to the last bit;
// the functions of the package math do not promise that.

// degUnit is the number of steps per degree of the angles here.
const degUnit = 1000000000

// arcTan[i] is the arc tangent of 1/2^i, cordicK the product of their cosines times 1<<cordicBits.
var arcTan = [...]int64{45000000000, 26565051177, 14036243468, 7125016349, 3576334375, 1789910608, 895173710, 447614171,
	223810500, 111905677, 55952892, 27976453, 13988227, 6994114, 3497057, 1748528, 874264, 437132, 218566, 109283, 54642, 27321,
	13660, 6830, 3415, 1708, 854, 427, 213, 107, 53}

const (
	cordicK    = 652032874
	cordicBits = 30
)

// sinCos returns sine and cosine of a (in 1/degUnit degrees) times 1<<cordicBits.
func sinCos(a int64) (sin, cos int64) {
	a %= 360 * degUnit
	if a > 180*degUnit {
		a -= 360 * degUnit
	} else if a < -180*degUnit {
		a += 360 * degUnit
	}
	x, y := int64(cordicK), int64(0)
	if a > 90*degUnit {
		a, x = a-180*degUnit, -x
	} else if a < -90*degUnit {
		a, x = a+180*degUnit, -x
	}
	for i, t := range arcTan {
		dx, dy := y>>uint(i), x>>uint(i)
		if a >= 0 {
			x, y, a = x-dx, y+dy, a-t
		} else {
			x, y, a = x+dx, y-dy, a+t
		}
	}
	return y, x
}

// heading is the direction (0 to 360 degrees, 0 = north) of x to the east and y to the north,
// both at most maxKnots.
func heading(x, y int64) int64 {
	a := int64(0)
	if y < 0 {
		x, y, a = -x, -y, 180*degUnit
	}
	if x == 0 {
		return a
	}
	x, y = x<<cordicBits, y<<cordicBits
	for i, t := range arcTan {
		dx, dy := y>>uint(i), x>>uint(i)
		if x >= 0 {
			x, y, a = x-dx, y+dy, a+t
		} else {
			x, y, a = x+dx, y-dy, a-t
		}
	}
	if a < 0 {
		a += 360 * degUnit
	}
	return a
}

// rootRound is the square root of n, rounded.
func rootRound(n uint64) int64 {
	r := uint64(0)
	for b := uint64(1) << uint((bits.Len64(n)+1)/2); b > 0; b >>= 1 {
		if s := r + b; s*s <= n {
			r = s
		}
	}
	if n-r*r > r {
		r++
	}
	return int64(r)
}

// divRound is a/b to the nearest whole number, halves away from zero. b must not be 0.
func divRound(a, b int64) int64 {
	if b < 0 {
		a, b = -a, -b
	}
	if a < 0 {
		return -((-a + b/2) / b)
	}
	return (a + b/2) / b
}

func clamp(v, limit int64) int64 {
	if v > limit {
		return limit
	}
	if v < -limit {
		return -limit
	}
	return v
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
