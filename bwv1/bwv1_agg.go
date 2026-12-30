package bwv1

import (
	"math"
	"math/bits"
)

// u128 holds an unsigned 128-bit integer (hi*2^64 + lo).
type u128 struct {
	hi, lo uint64
}

func (a u128) addU64(b uint64) u128 {
	lo, c := bits.Add64(a.lo, b, 0)
	return u128{hi: a.hi + c, lo: lo}
}

func (a u128) addShiftedU64(b uint64, shift uint) u128 {
	if b == 0 {
		return a
	}
	if shift == 0 {
		return a.addU64(b)
	}
	var addLo, addHi uint64
	if shift < 64 {
		addLo = b << shift
		addHi = b >> (64 - shift)
	} else {
		addHi = b << (shift - 64)
	}
	lo, c := bits.Add64(a.lo, addLo, 0)
	return u128{hi: a.hi + addHi + c, lo: lo}
}

func u128Mul(a, b uint64) u128 {
	hi, lo := bits.Mul64(a, b)
	return u128{hi: hi, lo: lo}
}

// i128 holds a two's-complement signed 128-bit integer.
type i128 struct {
	hi int64
	lo uint64
}

func i128FromI64(v int64) i128 {
	return i128{hi: v >> 63, lo: uint64(v)}
}

func i128FromU128(u u128) i128 {
	return i128{hi: int64(u.hi), lo: u.lo}
}

func i128MulI64U64(a int64, b uint64) i128 {
	if a >= 0 {
		hi, lo := bits.Mul64(uint64(a), b)
		return i128{hi: int64(hi), lo: lo}
	}
	hi, lo := bits.Mul64(uint64(-a), b)
	// Negate (hi, lo) in two's complement.
	nlo := -lo
	nhi := ^hi
	if lo == 0 {
		nhi++
	}
	return i128{hi: int64(nhi), lo: nlo}
}

func (a i128) addU128(b u128) i128 {
	lo, c := bits.Add64(a.lo, b.lo, 0)
	return i128{hi: a.hi + int64(b.hi+c), lo: lo}
}

func (a i128) addI128(b i128) i128 {
	lo, c := bits.Add64(a.lo, b.lo, 0)
	return i128{hi: a.hi + b.hi + int64(c), lo: lo}
}

func (a i128) subShiftedU64(b uint64, shift uint) i128 {
	var subLo, subHi uint64
	if shift == 0 {
		subLo = b
	} else if shift < 64 {
		subLo = b << shift
		subHi = b >> (64 - shift)
	} else {
		subHi = b << (shift - 64)
	}
	lo, borrow := bits.Sub64(a.lo, subLo, 0)
	return i128{hi: a.hi - int64(subHi+borrow), lo: lo}
}

func (a i128) toInt64() (int64, bool) {
	v := int64(a.lo)
	if a.hi != (v >> 63) {
		return 0, false
	}
	return v, true
}

func (a u128) toUint64() (uint64, bool) {
	if a.hi != 0 {
		return 0, false
	}
	return a.lo, true
}

func (c *BWV1Column) prefixMask() uint64 {
	if c.firstDiff >= 8 {
		return math.MaxUint64
	}
	if c.firstDiff == 0 {
		return 0
	}
	return ^uint64(0) << uint((8-c.firstDiff)*8)
}

func (c *BWV1Column) finalizeSum(sumK u128, count uint64) (sumI64 int64, sumU64 uint64, overflow bool) {
	if c.signed {
		// Exact identity: v = k - 2^63 for every signed row.
		signed := i128FromU128(sumK).subShiftedU64(count, 63)
		v, ok := signed.toInt64()
		return v, 0, !ok
	}
	v, ok := sumK.toUint64()
	return 0, v, !ok
}

// SumAll sums every row in c using byte-plane bank accumulation in exact 128-bit
// arithmetic. Zero allocations.
func (c *BWV1Column) SumAll() (sumI64 int64, sumU64 uint64, overflow bool) {
	if c.count == 0 {
		return 0, 0, false
	}
	count := uint64(c.count)
	sumK := u128Mul(c.minKey&c.prefixMask(), count)
	for b := c.firstDiff; b < 8; b++ {
		var bankSum uint64
		for _, v := range c.banks[b] {
			bankSum += uint64(v)
		}
		sumK = sumK.addShiftedU64(bankSum, uint((7-b)*8))
	}
	return c.finalizeSum(sumK, count)
}

// SumMasked sums all rows whose bit is set in the LSB-first mask using byte-plane
// banks in exact 128-bit arithmetic. Unused high bits past c.count are ignored.
// Zero allocations.
func (c *BWV1Column) SumMasked(mask []uint64) (sumI64 int64, sumU64 uint64, count uint64, overflow bool) {
	if c.count == 0 || len(mask) == 0 {
		return 0, 0, 0, false
	}
	words := (c.count + 63) >> 6
	if len(mask) < words {
		words = len(mask)
	}
	var bankSums [8]uint64
	for wi := range words {
		m := mask[wi]
		rowBase := wi << 6
		if rowBase+64 > c.count {
			rem := uint(c.count - rowBase)
			m &= (uint64(1) << rem) - 1
		}
		if m == 0 {
			continue
		}
		count += uint64(bits.OnesCount64(m))
		for m != 0 {
			bit := bits.TrailingZeros64(m)
			row := rowBase + bit
			for b := c.firstDiff; b < 8; b++ {
				bankSums[b] += uint64(c.banks[b][row])
			}
			m &= m - 1
		}
	}
	if count == 0 {
		return 0, 0, 0, false
	}
	sumK := u128Mul(c.minKey&c.prefixMask(), count)
	for b := c.firstDiff; b < 8; b++ {
		sumK = sumK.addShiftedU64(bankSums[b], uint((7-b)*8))
	}
	sumI64, sumU64, overflow = c.finalizeSum(sumK, count)
	return sumI64, sumU64, count, overflow
}

// SumSelected sums the rows listed in sel using byte-plane banks in exact
// 128-bit arithmetic. Out-of-bounds indices are ignored safely. Zero allocations.
func (c *BWV1Column) SumSelected(sel []uint32) (sumI64 int64, sumU64 uint64, overflow bool) {
	if c.count == 0 || len(sel) == 0 {
		return 0, 0, false
	}
	var bankSums [8]uint64
	var count uint64
	for _, rU32 := range sel {
		r := int(rU32)
		if uint(r) >= uint(c.count) {
			continue
		}
		count++
		for b := c.firstDiff; b < 8; b++ {
			bankSums[b] += uint64(c.banks[b][r])
		}
	}
	if count == 0 {
		return 0, 0, false
	}
	sumK := u128Mul(c.minKey&c.prefixMask(), count)
	for b := c.firstDiff; b < 8; b++ {
		sumK = sumK.addShiftedU64(bankSums[b], uint((7-b)*8))
	}
	return c.finalizeSum(sumK, count)
}
