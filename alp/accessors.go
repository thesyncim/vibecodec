package alp

import (
	"encoding/binary"
	"math"
)

// HeaderLen is the fixed byte length of an ALP1 frame header.
const HeaderLen = alpHdrLen

// RetainedBytes returns the approximate heap capacity held by reusable scratch
// buffers so callers can enforce pool retention budgets. Returns 0 if s is nil.
func (s *ALPScratch) RetainedBytes() int {
	if s == nil {
		return 0
	}
	return 8*(cap(s.encoded)+cap(s.deltas)+cap(s.excBits)+cap(s.decWork)) +
		4*cap(s.excPos) + 2*cap(s.excLens) +
		cap(s.excBytes) + cap(s.packed) + cap(s.bestBuf)
}

// Width returns the FOR or FOR-delta bit width (0..63) for compressed modes.
func (v *ALPView) Width() uint8 {
	if v == nil {
		return 0
	}
	return v.width
}

// Base returns the FOR base value (FOR modes) or initial row value (delta modes).
func (v *ALPView) Base() int64 {
	if v == nil {
		return 0
	}
	return v.base
}

// DeltaBase returns the FOR base applied to consecutive deltas in delta modes.
func (v *ALPView) DeltaBase() int64 {
	if v == nil {
		return 0
	}
	return v.dBase
}

// MinVal returns the minimum encoded non-exception integer value.
func (v *ALPView) MinVal() int64 {
	if v == nil {
		return 0
	}
	return v.minVal
}

// MaxVal returns the maximum encoded non-exception integer value.
func (v *ALPView) MaxVal() int64 {
	if v == nil {
		return 0
	}
	return v.maxVal
}

// Packed returns a read-only view of the bit-packed integer payload bytes.
func (v *ALPView) Packed() []byte {
	if v == nil {
		return nil
	}
	return v.packed
}

// ExcPosAt returns the row index of the i-th exception (0 <= i < v.Exceptions()).
// Returns math.MaxUint32 if v is nil or i is out of range.
func (v *ALPView) ExcPosAt(i int) uint32 {
	if v == nil || i < 0 || i >= v.excCount {
		return math.MaxUint32
	}
	return v.excPosAt(i)
}

// ExcLenAt returns the raw byte length of the i-th decimal exception
// (0 <= i < v.Exceptions()). Returns 0 if v is nil, not a decimal mode with
// exception lengths, or i is out of range.
func (v *ALPView) ExcLenAt(i int) uint16 {
	if v == nil || i < 0 || i >= v.excCount || (i+1)*2 > len(v.excLens) {
		return 0
	}
	return binary.LittleEndian.Uint16(v.excLens[i*2:])
}

// FindExcIndex returns the exception slot index for row using binary search,
// or -1 if row is not stored in the exception list.
func (v *ALPView) FindExcIndex(row uint32) int {
	if v == nil || v.excCount == 0 {
		return -1
	}
	return v.findExcIndex(row)
}

// CountALPDecimalRange counts rows whose exact decimal value lies in [lo, hi]
// directly over the compressed ALP1 stream with zero ASCII formatting and zero
// heap allocations.
func (v *ALPView) CountALPDecimalRange(lo, hi ALPDecimal, loIncl, hiIncl bool) (int, error) {
	return v.countDecimalRange(lo, hi, loIncl, hiIncl)
}

// FormatCanonicalDecimal appends the canonical JSON decimal spelling for
// mant * 10^(-scale) to dst with zero heap allocations.
func FormatCanonicalDecimal(dst []byte, mant int64, scale uint8) []byte {
	return formatCanonicalDecimal(dst, mant, scale)
}

// CountRangeInt64 counts elements x in src satisfying uint64(x)-loU <= span,
// using SIMD kernels when GOEXPERIMENT=simd is enabled.
func CountRangeInt64(src []int64, loU, span uint64) int {
	return alpCountRangeInt64SIMD(src, loU, span)
}

// DecimalSpellingInRange reports whether the JSON decimal spelling raw lies in
// the interval defined by (lo, hi, loIncl, hiIncl).
func DecimalSpellingInRange(raw []byte, lo, hi ALPDecimal, loIncl, hiIncl bool) bool {
	return decimalSpellingInRange(raw, lo, hi, loIncl, hiIncl)
}
