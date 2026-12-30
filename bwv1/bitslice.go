package bwv1

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math/bits"
)

const (
	bsl1Magic           = "BSL1"
	bsl1Version    byte = 1
	bsl1HdrLen          = 20
	bsl1TrailerLen      = 4
)

// ErrBSL1Corrupt reports a corrupt, truncated, or invalid BSL1 bit-sliced column.
var ErrBSL1Corrupt = errors.New("bwv1: corrupt BSL1 bit-sliced column")

// BitSliceColumn is an immutable vertical bit-plane column view (BSL1).
// Each row r stores unsigned offset off = uint64(v) - uint64(base) across
// `width` contiguous LSB-first 64-bit bit planes (0 <= width <= 64).
// Constant columns have width == 0 and store zero planes.
//
// Wire layout (little-endian):
//
//	[0:4]   magic   = "BSL1"
//	[4]     version = 1
//	[5]     width   = uint8 (0..64)
//	[6:8]   reserved = 0
//	[8:12]  count   = uint32
//	[12:20] base    = int64
//	planes[0..width-1], each ceil(count/64) uint64 words
//	trailer CRC32C (4 bytes)
type BitSliceColumn struct {
	count  int
	width  int
	words  int
	base   int64
	planes [64][]uint64 // borrows decoded word backing or raw bytes via zero-copy reader
	raw    []byte       // contiguous plane bytes (width * words * 8)
}

// Count returns the number of rows in the column.
func (c *BitSliceColumn) Count() int { return c.count }

// Width returns the number of stored bit planes (0..64).
func (c *BitSliceColumn) Width() int { return c.width }

// Base returns the minimum int64 value (offset 0).
func (c *BitSliceColumn) Base() int64 { return c.base }

// EncodeBitSliceInt64 encodes vals as a BSL1 vertical bit-sliced column into dst
// with a CRC32C trailer.
func EncodeBitSliceInt64(dst []byte, vals []int64) ([]byte, error) {
	if uint64(len(vals)) > bwv1MaxCount {
		return nil, ErrBSL1Corrupt
	}
	n := len(vals)
	if n == 0 {
		total := bsl1HdrLen + bsl1TrailerLen
		if cap(dst) < total {
			dst = make([]byte, total)
		} else {
			dst = dst[:total]
		}
		copy(dst[0:4], bsl1Magic)
		dst[4] = bsl1Version
		dst[5] = 0
		dst[6], dst[7] = 0, 0
		binary.LittleEndian.PutUint32(dst[8:12], 0)
		binary.LittleEndian.PutUint64(dst[12:20], 0)
		crc := crc32.Checksum(dst[:total-bsl1TrailerLen], bwv1CRC32CTable)
		binary.LittleEndian.PutUint32(dst[total-bsl1TrailerLen:], crc)
		return dst, nil
	}
	mn, mx := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < mn {
			mn = v
		}
		if v > mx {
			mx = v
		}
	}
	maxOff := uint64(mx) - uint64(mn)
	width := bits.Len64(maxOff)
	words := (n + 63) >> 6
	planeBytes := width * words * 8
	total := bsl1HdrLen + planeBytes + bsl1TrailerLen
	if cap(dst) < total {
		dst = make([]byte, total)
	} else {
		dst = dst[:total]
		clear(dst[bsl1HdrLen : bsl1HdrLen+planeBytes])
	}
	copy(dst[0:4], bsl1Magic)
	dst[4] = bsl1Version
	dst[5] = byte(width)
	dst[6], dst[7] = 0, 0
	binary.LittleEndian.PutUint32(dst[8:12], uint32(n))
	binary.LittleEndian.PutUint64(dst[12:20], uint64(mn))
	body := dst[bsl1HdrLen : bsl1HdrLen+planeBytes]
	baseU := uint64(mn)
	planeStride := words * 8
	for wi := range words {
		start := wi << 6
		end := min(start+64, n)
		// Transpose 64 rows into `width` bit planes.
		var wBuf [64]uint64
		for r := start; r < end; r++ {
			off := uint64(vals[r]) - baseU
			bit := uint64(1) << uint(r-start)
			for off != 0 {
				p := bits.TrailingZeros64(off)
				wBuf[p] |= bit
				off &= off - 1
			}
		}
		for p := range width {
			binary.LittleEndian.PutUint64(body[p*planeStride+wi*8:], wBuf[p])
		}
	}
	crc := crc32.Checksum(dst[:total-bsl1TrailerLen], bwv1CRC32CTable)
	binary.LittleEndian.PutUint32(dst[total-bsl1TrailerLen:], crc)
	return dst, nil
}

// OpenBitSliceView strictly validates magic, version, bounds, unused tail bits,
// and CRC32C, returning a zero-copy, zero-allocation view over data.
func OpenBitSliceView(data []byte) (BitSliceColumn, error) {
	if len(data) < bsl1HdrLen+bsl1TrailerLen {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	if string(data[0:4]) != bsl1Magic || data[4] != bsl1Version {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	width := int(data[5])
	if width > 64 || data[6] != 0 || data[7] != 0 {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	count := uint64(binary.LittleEndian.Uint32(data[8:12]))
	base := int64(binary.LittleEndian.Uint64(data[12:20]))
	if count == 0 && (width != 0 || base != 0) {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	words := (count + 63) >> 6
	planeBytes := uint64(width) * words * 8
	wantLen := uint64(bsl1HdrLen) + planeBytes + uint64(bsl1TrailerLen)
	if uint64(len(data)) != wantLen {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	wantCRC := binary.LittleEndian.Uint32(data[len(data)-bsl1TrailerLen:])
	gotCRC := crc32.Checksum(data[:len(data)-bsl1TrailerLen], bwv1CRC32CTable)
	if gotCRC != wantCRC {
		return BitSliceColumn{}, ErrBSL1Corrupt
	}
	raw := data[bsl1HdrLen : bsl1HdrLen+int(planeBytes)]
	// Reject non-zero unused high bits in every plane's tail word.
	if rem := count & 63; rem != 0 && width > 0 {
		tailMask := (uint64(1) << rem) - 1
		stride := int(words) * 8
		tailOff := (int(words) - 1) * 8
		for p := range width {
			last := binary.LittleEndian.Uint64(raw[p*stride+tailOff:])
			if last&^tailMask != 0 {
				return BitSliceColumn{}, ErrBSL1Corrupt
			}
		}
	}
	return BitSliceColumn{
		count: int(count),
		width: width,
		words: int(words),
		base:  base,
		raw:   raw,
	}, nil
}

// SumAll computes the exact signed sum b*count + sum_{i=0}^{w-1} 2^i * popcount(B_i)
// in 128-bit arithmetic without reconstructing individual integers. Zero allocations.
func (c *BitSliceColumn) SumAll() (sum int64, overflow bool) {
	if c.count == 0 {
		return 0, false
	}
	acc := i128MulI64U64(c.base, uint64(c.count))
	stride := c.words * 8
	for p := range c.width {
		plane := c.raw[p*stride : (p+1)*stride]
		var pc uint64
		for wi := range c.words {
			pc += uint64(bits.OnesCount64(binary.LittleEndian.Uint64(plane[wi*8:])))
		}
		if pc != 0 {
			acc = acc.addI128(i128ShiftU64(pc, uint(p)))
		}
	}
	v, ok := acc.toInt64()
	return v, !ok
}

// SumMasked computes the exact signed sum
//
//	SUM = base * |M| + sum_{i=0}^{width-1} 2^i * popcount(M & B_i)
//
// over all rows selected by the LSB-first mask in exact 128-bit arithmetic
// without reconstructing individual integers. Zero allocations.
func (c *BitSliceColumn) SumMasked(mask []uint64) (sum int64, count uint64, overflow bool) {
	if c.count == 0 || len(mask) == 0 {
		return 0, 0, false
	}
	words := c.words
	if len(mask) < words {
		words = len(mask)
	}
	var tailMask uint64 = ^uint64(0)
	if rem := uint(c.count & 63); rem != 0 {
		tailMask = (uint64(1) << rem) - 1
	}
	for wi := range words {
		m := mask[wi]
		if wi == c.words-1 {
			m &= tailMask
		}
		count += uint64(bits.OnesCount64(m))
	}
	if count == 0 {
		return 0, 0, false
	}
	acc := i128MulI64U64(c.base, count)
	stride := c.words * 8
	for p := range c.width {
		plane := c.raw[p*stride : (p+1)*stride]
		var pc uint64
		for wi := range words {
			m := mask[wi]
			if wi == c.words-1 {
				m &= tailMask
			}
			if m == 0 {
				continue
			}
			w := binary.LittleEndian.Uint64(plane[wi*8:])
			pc += uint64(bits.OnesCount64(m & w))
		}
		if pc != 0 {
			acc = acc.addI128(i128ShiftU64(pc, uint(p)))
		}
	}
	v, ok := acc.toInt64()
	return v, count, !ok
}

func i128ShiftU64(v uint64, shift uint) i128 {
	if shift == 0 {
		return i128{lo: v}
	}
	if shift < 64 {
		return i128{hi: int64(v >> (64 - shift)), lo: v << shift}
	}
	return i128{hi: int64(v << (shift - 64))}
}

// MinMasked computes the exact minimum value over rows selected by mask using
// MSB-to-LSB bit-plane narrowing without reconstructing individual integers.
// scratch must be writable (reused across calls for 0 allocs warm; nil allocates).
func (c *BitSliceColumn) MinMasked(mask []uint64, scratch []uint64) (minVal int64, ok bool) {
	if c.count == 0 || len(mask) == 0 {
		return 0, false
	}
	words := min(c.words, len(mask))
	if cap(scratch) < words {
		scratch = make([]uint64, words)
	} else {
		scratch = scratch[:words]
	}
	var tailMask uint64 = ^uint64(0)
	if rem := uint(c.count & 63); rem != 0 {
		tailMask = (uint64(1) << rem) - 1
	}
	any := false
	for wi := range words {
		m := mask[wi]
		if wi == c.words-1 {
			m &= tailMask
		}
		scratch[wi] = m
		if m != 0 {
			any = true
		}
	}
	if !any {
		return 0, false
	}
	var off uint64
	stride := c.words * 8
	for p := c.width - 1; p >= 0; p-- {
		plane := c.raw[p*stride : (p+1)*stride]
		hasZero := false
		for wi := range words {
			m := scratch[wi]
			if m == 0 {
				continue
			}
			w := binary.LittleEndian.Uint64(plane[wi*8:])
			if m&^w != 0 {
				hasZero = true
				break
			}
		}
		if hasZero {
			for wi := range words {
				m := scratch[wi]
				if m == 0 {
					continue
				}
				scratch[wi] = m &^ binary.LittleEndian.Uint64(plane[wi*8:])
			}
		} else {
			off |= uint64(1) << uint(p)
		}
	}
	return int64(uint64(c.base) + off), true
}

// MaxMasked computes the exact maximum value over rows selected by mask using
// MSB-to-LSB bit-plane narrowing without reconstructing individual integers.
// scratch must be writable (reused across calls for 0 allocs warm; nil allocates).
func (c *BitSliceColumn) MaxMasked(mask []uint64, scratch []uint64) (maxVal int64, ok bool) {
	if c.count == 0 || len(mask) == 0 {
		return 0, false
	}
	words := min(c.words, len(mask))
	if cap(scratch) < words {
		scratch = make([]uint64, words)
	} else {
		scratch = scratch[:words]
	}
	var tailMask uint64 = ^uint64(0)
	if rem := uint(c.count & 63); rem != 0 {
		tailMask = (uint64(1) << rem) - 1
	}
	any := false
	for wi := range words {
		m := mask[wi]
		if wi == c.words-1 {
			m &= tailMask
		}
		scratch[wi] = m
		if m != 0 {
			any = true
		}
	}
	if !any {
		return 0, false
	}
	var off uint64
	stride := c.words * 8
	for p := c.width - 1; p >= 0; p-- {
		plane := c.raw[p*stride : (p+1)*stride]
		hasOne := false
		for wi := range words {
			m := scratch[wi]
			if m == 0 {
				continue
			}
			w := binary.LittleEndian.Uint64(plane[wi*8:])
			if m&w != 0 {
				hasOne = true
				break
			}
		}
		if hasOne {
			off |= uint64(1) << uint(p)
			for wi := range words {
				m := scratch[wi]
				if m == 0 {
					continue
				}
				scratch[wi] = m & binary.LittleEndian.Uint64(plane[wi*8:])
			}
		}
	}
	return int64(uint64(c.base) + off), true
}

func (c *BitSliceColumn) wordGE(wi int, target uint64, initMask uint64) uint64 {
	eq := initMask
	gt := uint64(0)
	stride := c.words * 8
	for p := c.width - 1; p >= 0 && eq != 0; p-- {
		w := binary.LittleEndian.Uint64(c.raw[p*stride+wi*8:])
		if (target>>uint(p))&1 != 0 {
			eq &= w
		} else {
			gt |= eq & w
			eq &^= w
		}
	}
	return gt | eq
}

func (c *BitSliceColumn) wordLE(wi int, target uint64, initMask uint64) uint64 {
	eq := initMask
	lt := uint64(0)
	stride := c.words * 8
	for p := c.width - 1; p >= 0 && eq != 0; p-- {
		w := binary.LittleEndian.Uint64(c.raw[p*stride+wi*8:])
		if (target>>uint(p))&1 != 0 {
			lt |= eq &^ w
			eq &= w
		} else {
			eq &^= w
		}
	}
	return lt | eq
}

// FilterRangeMaskInto computes the selection mask of rows in inMask (or all
// rows when inMask is nil) whose value satisfies the inclusive bounds
// [lo (if hasLo), hi (if hasHi)] using 64-row word-parallel MSB-to-LSB plane
// comparisons without reconstructing individual integers. Zero allocations warm.
func (c *BitSliceColumn) FilterRangeMaskInto(
	lo, hi int64,
	hasLo, hasHi bool,
	inMask []uint64,
	dstMask []uint64,
) (out []uint64, count uint64) {
	if c.count == 0 {
		return dstMask[:0], 0
	}
	words := c.words
	if inMask != nil && len(inMask) < words {
		words = len(inMask)
	}
	if cap(dstMask) < words {
		dstMask = make([]uint64, words)
	} else {
		dstMask = dstMask[:words]
	}
	if words == 0 {
		return dstMask, 0
	}
	if hasLo && hasHi && lo > hi {
		clear(dstMask)
		return dstMask, 0
	}
	maxOff := ^uint64(0)
	if c.width < 64 {
		maxOff = (uint64(1) << uint(c.width)) - 1
	}
	var loOff, hiOff uint64
	if hasLo {
		if lo <= c.base {
			hasLo = false
		} else {
			loOff = uint64(lo) - uint64(c.base)
			if loOff > maxOff {
				clear(dstMask)
				return dstMask, 0
			}
		}
	}
	if hasHi {
		if hi < c.base {
			clear(dstMask)
			return dstMask, 0
		}
		hiOff = uint64(hi) - uint64(c.base)
		if hiOff >= maxOff {
			hasHi = false
		}
	}
	var tailMask uint64 = ^uint64(0)
	if rem := uint(c.count & 63); rem != 0 {
		tailMask = (uint64(1) << rem) - 1
	}
	for wi := range words {
		m := ^uint64(0)
		if inMask != nil {
			m = inMask[wi]
		}
		if wi == c.words-1 {
			m &= tailMask
		}
		if m != 0 && hasLo {
			m = c.wordGE(wi, loOff, m)
		}
		if m != 0 && hasHi {
			m = c.wordLE(wi, hiOff, m)
		}
		dstMask[wi] = m
		count += uint64(bits.OnesCount64(m))
	}
	return dstMask, count
}

// AggRangeMasked filters rows in inMask (or all rows when nil) to [lo, hi] and
// computes exact COUNT, SUM (128-bit checked), MIN, and MAX directly in the
// bit-sliced domain without reconstructing individual integers. Zero allocs warm.
func (c *BitSliceColumn) AggRangeMasked(
	lo, hi int64,
	hasLo, hasHi bool,
	inMask, scratchMask, scratchCand []uint64,
) (count uint64, sum, minVal, maxVal int64, hasVal, overflow bool) {
	mask, cnt := c.FilterRangeMaskInto(lo, hi, hasLo, hasHi, inMask, scratchMask)
	if cnt == 0 {
		return 0, 0, 0, 0, false, false
	}
	s, _, ov := c.SumMasked(mask)
	mn, okMin := c.MinMasked(mask, scratchCand)
	mx, okMax := c.MaxMasked(mask, scratchCand)
	if !okMin || !okMax {
		return 0, 0, 0, 0, false, false
	}
	return cnt, s, mn, mx, true, ov
}
