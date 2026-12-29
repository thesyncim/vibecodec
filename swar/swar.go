// Package swar provides branchless SWAR packed-lane scanners and arbitrary
// bit-width reservoir scanners for little-endian bit-packed unsigned integers.
// Zero allocations, zero unsafe, zero CGO.
package swar

import (
	"encoding/binary"
	"math/bits"
)

// CmpOp selects the comparison predicate evaluated over packed lanes.
type CmpOp uint8

const (
	// CmpEqual matches lanes equal to lo.
	CmpEqual CmpOp = iota
	// CmpLess matches lanes strictly less than lo.
	CmpLess
	// CmpBetween matches lanes in the half-open interval [lo, hi).
	CmpBetween
)

// Spec describes a fixed-width lane layout packed into little-endian 64-bit
// words for branchless SWAR scanning.
type Spec struct {
	width  int
	rows   int
	stride int
	rep    uint64
	half   uint64
}

const (
	mul7  = uint64(1 | 1<<7 | 1<<14 | 1<<21 | 1<<28 | 1<<35 | 1<<42 | 1<<49)
	mul8  = uint64(0x0101010101010101)
	mul10 = uint64(1 | 1<<10 | 1<<20 | 1<<30)
	mul16 = uint64(0x0001000100010001)
)

var (
	// Spec7 describes eight 7-bit lanes packed into 7 bytes.
	Spec7 = Spec{width: 7, rows: 8, stride: 7, rep: mul7, half: 0x40}
	// Spec8 describes eight 8-bit lanes packed into 8 bytes.
	Spec8 = Spec{width: 8, rows: 8, stride: 8, rep: mul8, half: 0x80}
	// Spec10 describes four 10-bit lanes packed into 5 bytes.
	Spec10 = Spec{width: 10, rows: 4, stride: 5, rep: mul10, half: 0x200}
	// Spec16 describes four 16-bit lanes packed into 8 bytes.
	Spec16 = Spec{width: 16, rows: 4, stride: 8, rep: mul16, half: 0x8000}
)

// ReadBits reads width bits (0..64) starting at bit offset bit from a
// little-endian bit-packed byte slice.
func ReadBits(src []byte, bit, width int) uint64 {
	if width <= 0 {
		return 0
	}
	byteIndex := bit >> 3
	shift := bit & 7
	n := len(src)
	if byteIndex+8 <= n && shift+width <= 64 {
		v := binary.LittleEndian.Uint64(src[byteIndex:]) >> uint(shift)
		if width == 64 {
			return v
		}
		return v & ((uint64(1) << uint(width)) - 1)
	}
	if byteIndex+4 <= n && shift+width <= 32 {
		v := uint64(binary.LittleEndian.Uint32(src[byteIndex:]) >> uint(shift))
		if width == 32 {
			return v
		}
		return v & ((uint64(1) << uint(width)) - 1)
	}
	if byteIndex+2 <= n && shift+width <= 16 {
		v := uint64(binary.LittleEndian.Uint16(src[byteIndex:]) >> uint(shift))
		return v & ((uint64(1) << uint(width)) - 1)
	}
	if byteIndex < n && shift+width <= 8 {
		return uint64((src[byteIndex] >> uint(shift)) & ((1 << uint(width)) - 1))
	}
	var value uint64
	written := 0
	for width > 0 {
		byteIndex = bit >> 3
		shift = bit & 7
		take := min(width, 8-shift)
		mask := byte(1<<uint(take)) - 1
		value |= uint64((src[byteIndex]>>uint(shift))&mask) << uint(written)
		written += take
		bit += take
		width -= take
	}
	return value
}

func hasPackedBytes(data []byte, count, width int) bool {
	if width == 0 {
		return true
	}
	return uint64(len(data)) >= (uint64(count)*uint64(width)+7)>>3
}

func countReservoir(data []byte, count, width int, lo, hi uint64, op CmpOp) (matched int) {
	if width > 56 {
		for row := 0; row < count; row++ {
			v := ReadBits(data, row*width, width)
			switch op {
			case CmpEqual:
				if v == lo {
					matched++
				}
			case CmpLess:
				if v < lo {
					matched++
				}
			default:
				if v >= lo && v < hi {
					matched++
				}
			}
		}
		return matched
	}
	mask := uint64(1)<<uint(width) - 1
	var reservoir uint64
	available, cursor := 0, 0
	for range count {
		for available < width {
			reservoir |= uint64(data[cursor]) << uint(available)
			cursor++
			available += 8
		}
		v := reservoir & mask
		switch op {
		case CmpEqual:
			if v == lo {
				matched++
			}
		case CmpLess:
			if v < lo {
				matched++
			}
		default:
			if v >= lo && v < hi {
				matched++
			}
		}
		reservoir >>= uint(width)
		available -= width
	}
	return matched
}

// CountEqual counts fixed-width little-endian packed unsigned lanes equal to
// want. Trailing padding bits after count lanes are ignored. Returns 0 if
// data is shorter than the packed byte length for count*width bits.
func CountEqual(data []byte, count, width int, want uint64) int {
	if count <= 0 || width < 0 || width > 64 {
		return 0
	}
	if width == 0 {
		if want == 0 {
			return count
		}
		return 0
	}
	if !hasPackedBytes(data, count, width) {
		return 0
	}
	switch width {
	case 7:
		return CountEqual7(data, count, want)
	case 8:
		return CountEqual8(data, count, want)
	case 10:
		return CountEqual10(data, count, want)
	case 16:
		return CountEqual16(data, count, want)
	}
	return countReservoir(data, count, width, want, 0, CmpEqual)
}

// CountLess counts packed unsigned lanes strictly below threshold. Returns 0 if
// data is shorter than the packed byte length for count*width bits.
func CountLess(data []byte, count, width int, threshold uint64) int {
	if count <= 0 || width < 0 || width > 64 || threshold == 0 {
		return 0
	}
	if width == 0 || (width < 64 && threshold >= uint64(1)<<uint(width)) {
		return count
	}
	if !hasPackedBytes(data, count, width) {
		return 0
	}
	switch width {
	case 7:
		return CountLess7(data, count, threshold)
	case 8:
		return CountLess8(data, count, threshold)
	case 10:
		return CountLess10(data, count, threshold)
	case 16:
		return CountLess16(data, count, threshold)
	}
	return countReservoir(data, count, width, threshold, 0, CmpLess)
}

// CountBetween counts packed unsigned lanes in the half-open interval
// [lower, upper). Empty and whole-domain intervals are answered in O(1);
// one-sided intervals reuse CountLess. Returns 0 if data is shorter than
// the packed byte length for count*width bits.
func CountBetween(data []byte, count, width int, lower, upper uint64) int {
	if count <= 0 || width < 0 || width > 64 || upper <= lower {
		return 0
	}
	if width == 0 {
		if lower == 0 && upper > 0 {
			return count
		}
		return 0
	}
	if width < 64 {
		limit := uint64(1) << uint(width)
		if lower >= limit {
			return 0
		}
		if upper > limit {
			upper = limit
		}
		if upper <= lower {
			return 0
		}
		if lower == 0 {
			return CountLess(data, count, width, upper)
		}
		if upper == limit {
			if !hasPackedBytes(data, count, width) {
				return 0
			}
			return count - CountLess(data, count, width, lower)
		}
	}
	if !hasPackedBytes(data, count, width) {
		return 0
	}
	switch width {
	case 7:
		return CountBetween7(data, count, lower, upper)
	case 8:
		return CountBetween8(data, count, lower, upper)
	case 10:
		return CountBetween10(data, count, lower, upper)
	case 16:
		return CountBetween16(data, count, lower, upper)
	}
	return countReservoir(data, count, width, lower, upper, CmpBetween)
}

func loadTailWord(data []byte, cursor, n int) uint64 {
	var w uint64
	for i := range n {
		w |= uint64(data[cursor+i]) << uint(i*8)
	}
	return w
}

func swarCountEqual(data []byte, count int, spec Spec, want uint64) (matched int) {
	maxVal := spec.half*2 - 1
	if count <= 0 || want > maxVal || !hasPackedBytes(data, count, spec.width) {
		return 0
	}
	low := (spec.half - 1) * spec.rep
	hi := spec.half * spec.rep
	wantRep := want * spec.rep
	row, cursor := 0, 0
	for ; row+spec.rows <= count && cursor+8 <= len(data); row, cursor = row+spec.rows, cursor+spec.stride {
		x := binary.LittleEndian.Uint64(data[cursor:]) ^ wantRep
		z := ((x & low) + low) | x
		matched += bits.OnesCount64(^z & hi)
	}
	if spec.stride < 8 {
		for ; row+spec.rows <= count; row, cursor = row+spec.rows, cursor+spec.stride {
			x := loadTailWord(data, cursor, spec.stride) ^ wantRep
			z := ((x & low) + low) | x
			matched += bits.OnesCount64(^z & hi)
		}
	}
	for ; row < count; row++ {
		if ReadBits(data, row*spec.width, spec.width) == want {
			matched++
		}
	}
	return matched
}

func swarCountLess(data []byte, count int, spec Spec, threshold uint64) (matched int) {
	full := spec.half * 2
	if count <= 0 || threshold == 0 {
		return 0
	}
	if threshold >= full {
		return count
	}
	if !hasPackedBytes(data, count, spec.width) {
		return 0
	}
	low := (spec.half - 1) * spec.rep
	hi := spec.half * spec.rep
	row, cursor := 0, 0
	if threshold <= spec.half {
		bias := (spec.half - threshold) * spec.rep
		for ; row+spec.rows <= count && cursor+8 <= len(data); row, cursor = row+spec.rows, cursor+spec.stride {
			w := binary.LittleEndian.Uint64(data[cursor:])
			matched += bits.OnesCount64(^(w | ((w & low) + bias)) & hi)
		}
		if spec.stride < 8 {
			for ; row+spec.rows <= count; row, cursor = row+spec.rows, cursor+spec.stride {
				w := loadTailWord(data, cursor, spec.stride)
				matched += bits.OnesCount64(^(w | ((w & low) + bias)) & hi)
			}
		}
	} else {
		bias := (full - threshold) * spec.rep
		for ; row+spec.rows <= count && cursor+8 <= len(data); row, cursor = row+spec.rows, cursor+spec.stride {
			w := binary.LittleEndian.Uint64(data[cursor:])
			matched += bits.OnesCount64(^(w & ((w & low) + bias)) & hi)
		}
		if spec.stride < 8 {
			for ; row+spec.rows <= count; row, cursor = row+spec.rows, cursor+spec.stride {
				w := loadTailWord(data, cursor, spec.stride)
				matched += bits.OnesCount64(^(w & ((w & low) + bias)) & hi)
			}
		}
	}
	for ; row < count; row++ {
		if ReadBits(data, row*spec.width, spec.width) < threshold {
			matched++
		}
	}
	return matched
}

func swarCountBetween(data []byte, count int, spec Spec, lower, upper uint64) (matched int) {
	full := spec.half * 2
	if count <= 0 || upper <= lower || lower >= full || !hasPackedBytes(data, count, spec.width) {
		return 0
	}
	if upper > full {
		upper = full
	}
	low := (spec.half - 1) * spec.rep
	hi := spec.half * spec.rep
	span := upper - lower
	loLo := (lower & (spec.half - 1)) * spec.rep
	loHi := (lower & spec.half) * spec.rep
	row, cursor := 0, 0
	if span <= spec.half {
		bias := (spec.half - span) * spec.rep
		for ; row+spec.rows <= count && cursor+8 <= len(data); row, cursor = row+spec.rows, cursor+spec.stride {
			w := binary.LittleEndian.Uint64(data[cursor:])
			d := ((w | hi) - loLo) ^ ((w ^ loHi ^ hi) & hi)
			matched += bits.OnesCount64(^(d | ((d & low) + bias)) & hi)
		}
		if spec.stride < 8 {
			for ; row+spec.rows <= count; row, cursor = row+spec.rows, cursor+spec.stride {
				w := loadTailWord(data, cursor, spec.stride)
				d := ((w | hi) - loLo) ^ ((w ^ loHi ^ hi) & hi)
				matched += bits.OnesCount64(^(d | ((d & low) + bias)) & hi)
			}
		}
	} else {
		bias := (full - span) * spec.rep
		for ; row+spec.rows <= count && cursor+8 <= len(data); row, cursor = row+spec.rows, cursor+spec.stride {
			w := binary.LittleEndian.Uint64(data[cursor:])
			d := ((w | hi) - loLo) ^ ((w ^ loHi ^ hi) & hi)
			matched += bits.OnesCount64(^(d & ((d & low) + bias)) & hi)
		}
		if spec.stride < 8 {
			for ; row+spec.rows <= count; row, cursor = row+spec.rows, cursor+spec.stride {
				w := loadTailWord(data, cursor, spec.stride)
				d := ((w | hi) - loLo) ^ ((w ^ loHi ^ hi) & hi)
				matched += bits.OnesCount64(^(d & ((d & low) + bias)) & hi)
			}
		}
	}
	for ; row < count; row++ {
		if ReadBits(data, row*spec.width, spec.width)-lower < span {
			matched++
		}
	}
	return matched
}

// CountEqual7 counts 7-bit packed lanes equal to want using branchless SWAR.
func CountEqual7(data []byte, count int, want uint64) int {
	return swarCountEqual(data, count, Spec7, want)
}

// CountEqual8 counts 8-bit packed lanes equal to want using branchless SWAR.
func CountEqual8(data []byte, count int, want uint64) int {
	return swarCountEqual(data, count, Spec8, want)
}

// CountEqual10 counts 10-bit packed lanes equal to want using branchless SWAR.
func CountEqual10(data []byte, count int, want uint64) int {
	return swarCountEqual(data, count, Spec10, want)
}

// CountEqual16 counts 16-bit packed lanes equal to want using branchless SWAR.
func CountEqual16(data []byte, count int, want uint64) int {
	return swarCountEqual(data, count, Spec16, want)
}

// CountLess7 counts 7-bit packed lanes below threshold using branchless SWAR.
func CountLess7(data []byte, count int, threshold uint64) int {
	return swarCountLess(data, count, Spec7, threshold)
}

// CountLess8 counts 8-bit packed lanes below threshold using branchless SWAR.
func CountLess8(data []byte, count int, threshold uint64) int {
	return swarCountLess(data, count, Spec8, threshold)
}

// CountLess10 counts 10-bit packed lanes below threshold using branchless SWAR.
func CountLess10(data []byte, count int, threshold uint64) int {
	return swarCountLess(data, count, Spec10, threshold)
}

// CountLess16 counts 16-bit packed lanes below threshold using branchless SWAR.
func CountLess16(data []byte, count int, threshold uint64) int {
	return swarCountLess(data, count, Spec16, threshold)
}

// CountBetween7 counts 7-bit packed lanes in [lower, upper) using branchless SWAR.
func CountBetween7(data []byte, count int, lower, upper uint64) int {
	return swarCountBetween(data, count, Spec7, lower, upper)
}

// CountBetween8 counts 8-bit packed lanes in [lower, upper) using branchless SWAR.
func CountBetween8(data []byte, count int, lower, upper uint64) int {
	return swarCountBetween(data, count, Spec8, lower, upper)
}

// CountBetween10 counts 10-bit packed lanes in [lower, upper) using branchless SWAR.
func CountBetween10(data []byte, count int, lower, upper uint64) int {
	return swarCountBetween(data, count, Spec10, lower, upper)
}

// CountBetween16 counts 16-bit packed lanes in [lower, upper) using branchless SWAR.
func CountBetween16(data []byte, count int, lower, upper uint64) int {
	return swarCountBetween(data, count, Spec16, lower, upper)
}

// CountTail dispatches SWAR scanning for the tail of a 7/8/10/16-bit SIMD loop.
func CountTail(data []byte, count, width int, lo, hi uint64, op CmpOp) int {
	var spec Spec
	switch width {
	case 7:
		spec = Spec7
	case 8:
		spec = Spec8
	case 10:
		spec = Spec10
	default:
		spec = Spec16
	}
	switch op {
	case CmpEqual:
		return swarCountEqual(data, count, spec, lo)
	case CmpLess:
		return swarCountLess(data, count, spec, lo)
	default:
		return swarCountBetween(data, count, spec, lo, hi)
	}
}

// GuardSIMD handles trivial, out-of-range, and short-tail cases before entering
// a 7/8/10/16-bit SIMD scan loop. When done is true, early holds the exact result.
// For 7/10-bit equality with lo > maxVal, adjLo is clamped to maxVal+1 so SIMD
// lanes can never spuriously match.
func GuardSIMD(data []byte, count, width int, lo, hi uint64, op CmpOp) (early int, adjLo uint64, done bool) {
	maxVal := uint64(1)<<uint(width) - 1
	switch op {
	case CmpEqual:
		if count <= 0 {
			return 0, lo, true
		}
		if count < 32 {
			return CountTail(data, count, width, lo, hi, op), lo, true
		}
		if lo > maxVal {
			if width == 8 || width == 16 {
				return CountTail(data, count, width, lo, hi, op), lo, true
			}
			return 0, maxVal + 1, false
		}
	case CmpLess:
		if count <= 0 || lo == 0 {
			return 0, lo, true
		}
		if lo > maxVal {
			return count, lo, true
		}
		if count < 32 {
			return CountTail(data, count, width, lo, hi, op), lo, true
		}
	default:
		if count <= 0 || hi <= lo {
			return 0, lo, true
		}
		limit := maxVal
		if width == 7 || width == 10 {
			limit = maxVal + 1
		}
		if count < 32 || lo > maxVal || hi > limit {
			return CountTail(data, count, width, lo, hi, op), lo, true
		}
	}
	return 0, lo, false
}
