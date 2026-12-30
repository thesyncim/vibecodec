package compactprimary

import (
	"encoding/binary"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
)

// ValidOrderedIntegerFOR validates an admitted FOR stream whose packed
// unsigned deltas preserve signed int64 ordering (excluding width-64 and
// wrapping ranges).
func ValidOrderedIntegerFOR(v compactstream.View) (base int64, ok bool) {
	if !v.ValidIntegerFORData() || v.Width() == 64 || v.DictCount() != 0 ||
		len(v.DictDir()) != 0 || len(v.DictData()) != 0 {
		return 0, false
	}
	base = int64(binary.LittleEndian.Uint64(v.Data()))
	if w := v.Width(); w > 0 {
		maxDelta := (uint64(1) << w) - 1
		if base >= 0 && maxDelta > uint64(1<<63-1)-uint64(base) {
			return 0, false
		}
	}
	return base, true
}

// IntegerFORValue reads one row from an ordered integer FOR stream.
func IntegerFORValue(v compactstream.View, row int) (int64, bool) {
	if row < 0 || row >= v.Count() {
		return 0, false
	}
	base, ok := ValidOrderedIntegerFOR(v)
	if !ok {
		return 0, false
	}
	w := int(v.Width())
	return base + int64(compactstream.ReadBits(v.Data()[8:], row*w, w)), true
}

// CanonicalInt64Value parses only canonical JSON integer spellings across the
// full signed int64 range (no leading zeros, no "-0", no '+').
func CanonicalInt64Value(src []byte) (int64, bool) {
	if len(src) == 0 || len(src) > 20 {
		return 0, false
	}
	at := 0
	negative := src[0] == '-'
	if negative {
		at++
	}
	if at == len(src) || src[at] < '0' || src[at] > '9' {
		return 0, false
	}
	if src[at] == '0' && at+1 != len(src) {
		return 0, false
	}
	if negative && src[at] == '0' {
		return 0, false
	}
	limit := uint64(1<<63 - 1)
	if negative {
		limit++
	}
	var value uint64
	for ; at < len(src); at++ {
		if src[at] < '0' || src[at] > '9' {
			return 0, false
		}
		digit := uint64(src[at] - '0')
		if value > (limit-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
	}
	if negative {
		if value == uint64(1)<<63 {
			return -1 << 63, true
		}
		return -int64(value), true
	}
	return int64(value), true
}

// CheckedIntegerAdd returns a+b and false on signed int64 overflow.
func CheckedIntegerAdd(a, b int64) (int64, bool) {
	const minInt64 = -1 << 63
	const maxInt64 = 1<<63 - 1
	if b > 0 && a > maxInt64-b || b < 0 && a < minInt64-b {
		return 0, false
	}
	return a + b, true
}

// ZigzagDecode decodes a zigzag-encoded unsigned integer into a signed int64.
func ZigzagDecode(u uint64) int64 {
	return int64(u>>1) ^ -int64(u&1)
}

func walkDeltaBlock(data []byte, cursor, steps int, packed bool) (int64, bool) {
	if packed {
		if cursor < 0 || cursor > len(data)-9 {
			return 0, false
		}
		value := int64(binary.LittleEndian.Uint64(data[cursor:]))
		width := int(data[cursor+8])
		bits := data[cursor+9:]
		if width > 64 || uint64(len(bits)) < (uint64(steps)*uint64(width)+7)/8 {
			return 0, false
		}
		for i := range steps {
			var ok bool
			if value, ok = CheckedIntegerAdd(value, ZigzagDecode(compactstream.ReadBits(bits, i*width, width))); !ok {
				return 0, false
			}
		}
		return value, true
	}
	if cursor < 0 || cursor > len(data)-8 {
		return 0, false
	}
	value := int64(binary.LittleEndian.Uint64(data[cursor:]))
	cursor += 8
	for range steps {
		u, n, ok := compactstream.ReadUvarint(data[cursor:])
		if !ok || n <= 0 || n > len(data)-cursor {
			return 0, false
		}
		cursor += n
		if value, ok = CheckedIntegerAdd(value, ZigzagDecode(u)); !ok {
			return 0, false
		}
	}
	return value, true
}

// DeltaValue decodes one row from a compactstream Delta (packed=false) or
// DeltaPack (packed=true) stream with overflow checking.
func DeltaValue(v compactstream.View, row int, packed bool) (int64, bool) {
	if row < 0 || row >= v.Count() {
		return 0, false
	}
	data := v.Data()
	blocks := (v.Count() + compactstream.RestartRows - 1) / compactstream.RestartRows
	block := row / compactstream.RestartRows
	if block < 0 || block >= blocks || len(data) < 4*blocks {
		return 0, false
	}
	cursor := int(binary.LittleEndian.Uint32(data[block*4:]))
	return walkDeltaBlock(data, cursor, row-block*compactstream.RestartRows, packed)
}

// ExactDeltaKind verifies every restart block in a Delta or DeltaPack stream
// decodes without truncation or signed int64 overflow.
func ExactDeltaKind(v compactstream.View, packed bool) bool {
	count := v.Count()
	if count == 0 {
		return true
	}
	data := v.Data()
	blocks := (count + compactstream.RestartRows - 1) / compactstream.RestartRows
	if len(data) < 4*blocks {
		return false
	}
	for block := range blocks {
		cursor := int(binary.LittleEndian.Uint32(data[block*4:]))
		steps := min((block+1)*compactstream.RestartRows, count) - block*compactstream.RestartRows - 1
		if _, ok := walkDeltaBlock(data, cursor, steps, packed); !ok {
			return false
		}
	}
	return true
}

func bareIntegerSpelling(data []byte, value int64, prefix, suffix []byte) bool {
	return len(prefix) == 0 && len(suffix) == 0 &&
		(data[0]&1 == 0 || (value >= 0 && compactstream.CompactDecimalDigits(uint64(value)) == int(data[1])))
}

// IntegerStreamValue decodes one row of v as an exact canonical int64 across
// all supported compactstream encodings.
func IntegerStreamValue(v compactstream.View, row int) (int64, bool) {
	if row < 0 || row >= v.Count() {
		return 0, false
	}
	switch v.Kind() {
	case compactstream.KindRankAffine:
		if v.RankAffineIsNumber() {
			return v.RankAffineInteger(row)
		}
		return 0, false
	case compactstream.KindFOR:
		return IntegerFORValue(v, row)
	case compactstream.KindDelta:
		return DeltaValue(v, row, false)
	case compactstream.KindDeltaPack:
		return DeltaValue(v, row, true)
	case compactstream.KindDictionary:
		w := int(v.Width())
		id := int(compactstream.ReadBits(v.Data(), row*w, w))
		raw, ok := v.DictionaryEntry(id)
		if !ok {
			return 0, false
		}
		return CanonicalInt64Value(raw)
	case compactstream.KindFront:
		var scratch [20]byte
		return walkFrontBlock(v, row/compactstream.RestartRows, row, &scratch, false)
	case compactstream.KindPrefixInt, compactstream.KindAlphabet:
		// Reject long spellings before AppendValue can grow its destination.
		var scratch [20]byte
		if v.Kind() == compactstream.KindPrefixInt {
			value, ok := v.PrefixInteger(row)
			if !ok || value < 0 {
				return 0, false
			}
			prefix, prefixOK := v.DictionaryEntry(0)
			suffix, suffixOK := v.DictionaryEntry(1)
			if !prefixOK || !suffixOK {
				return 0, false
			}
			data := v.Data()
			if len(data) < 2 {
				return 0, false
			}
			if bareIntegerSpelling(data, value, prefix, suffix) {
				return value, true
			}
			digits := len(strconv.AppendInt(scratch[:0], value, 10))
			if data[0]&1 != 0 {
				digits = max(digits, int(data[1]))
			}
			if len(prefix)+len(suffix)+digits > len(scratch) {
				return 0, false
			}
		} else {
			_, prefix, suffix, ok := v.AlphabetParts()
			if !ok || len(prefix)+len(suffix) > len(scratch) {
				return 0, false
			}
			base, lengths, _, _, width := v.AlphabetBlock(row / compactstream.RestartRows)
			delta := compactstream.ReadBits(lengths, (row%compactstream.RestartRows)*width, width)
			remaining := uint64(len(scratch) - len(prefix) - len(suffix))
			if base > remaining || delta > remaining-base {
				return 0, false
			}
		}
		raw, ok := v.AppendValue(scratch[:0], row)
		if !ok {
			return 0, false
		}
		return CanonicalInt64Value(raw)
	default:
		return 0, false
	}
}

func stepFrontEntry(data []byte, cursor, prevLen, maxLen int) (nextCursor, prefix, suffix int, ok bool) {
	if cursor >= len(data) {
		return 0, 0, 0, false
	}
	packed := data[cursor]
	cursor++
	p, s := uint64(packed>>4), uint64(packed&15)
	if packed == 0xff {
		var n int
		p, n, ok = compactstream.ReadUvarint(data[cursor:])
		if !ok {
			return 0, 0, 0, false
		}
		cursor += n
		s, n, ok = compactstream.ReadUvarint(data[cursor:])
		if !ok {
			return 0, 0, 0, false
		}
		cursor += n
	}
	if p > uint64(prevLen) || s > uint64(maxLen)-p || s > uint64(len(data)-cursor) {
		return 0, 0, 0, false
	}
	return cursor, int(p), int(s), true
}

func walkFrontBlock(v compactstream.View, block, endRow int, scratch *[20]byte, checkEach bool) (int64, bool) {
	data := v.Data()
	cursor := int(binary.LittleEndian.Uint32(data[block*4:]))
	if cursor < 0 || cursor >= len(data) {
		return 0, false
	}
	length, n, ok := compactstream.ReadUvarint(data[cursor:])
	if !ok || length > uint64(len(scratch)) || length > uint64(len(data)-cursor-n) {
		return 0, false
	}
	cursor += n
	raw := scratch[:int(length)]
	copy(raw, data[cursor:cursor+int(length)])
	cursor += int(length)
	if checkEach {
		if _, ok := CanonicalInt64Value(raw); !ok {
			return 0, false
		}
	}
	for at := block * compactstream.RestartRows; at < endRow; at++ {
		nextCur, prefix, suffix, stepOK := stepFrontEntry(data, cursor, len(raw), len(scratch))
		if !stepOK {
			return 0, false
		}
		raw = scratch[:prefix+suffix]
		copy(raw[prefix:], data[nextCur:nextCur+suffix])
		cursor = nextCur + suffix
		if checkEach {
			if _, ok := CanonicalInt64Value(raw); !ok {
				return 0, false
			}
		}
	}
	if checkEach {
		return 0, true
	}
	return CanonicalInt64Value(raw)
}

func packed4MaxBelowScalar(data []byte, count, limit int) bool {
	if count <= 0 {
		return true
	}
	if limit <= 0 {
		return false
	}
	if limit >= 16 {
		return true
	}
	lim := uint8(limit)
	pairs := count >> 1
	i := 0
	if pairs >= 8 {
		add := uint64(16-lim) * 0x0101010101010101
		for ; i+8 <= pairs; i += 8 {
			w := binary.LittleEndian.Uint64(data[i:])
			lo := (w & 0x0f0f0f0f0f0f0f0f) + add
			hi := ((w >> 4) & 0x0f0f0f0f0f0f0f0f) + add
			if (lo|hi)&0x1010101010101010 != 0 {
				return false
			}
		}
	}
	for ; i < pairs; i++ {
		b := data[i]
		if b&0x0f >= lim || b>>4 >= lim {
			return false
		}
	}
	if count&1 != 0 && data[pairs]&0x0f >= lim {
		return false
	}
	return true
}

func unpackPacked4x32Scalar(dst *[32]uint8, src *[16]uint8) {
	for i := range 16 {
		b := src[i]
		dst[2*i] = b & 0x0f
		dst[2*i+1] = b >> 4
	}
}

func unpackPacked7x16Scalar(dst *[16]uint16, src *[16]uint8) {
	p0 := binary.LittleEndian.Uint64(src[0:8])
	for i := range 8 {
		dst[i] = uint16((p0 >> uint(i*7)) & 127)
	}
	p1 := binary.LittleEndian.Uint64(src[7:15])
	for i := range 8 {
		dst[8+i] = uint16((p1 >> uint(i*7)) & 127)
	}
}

func unpackPacked10x32Scalar(dst *[32]uint16, src *[40]uint8) {
	for g := range 7 {
		p := binary.LittleEndian.Uint64(src[g*5:])
		o := g * 4
		dst[o] = uint16(p & 1023)
		dst[o+1] = uint16((p >> 10) & 1023)
		dst[o+2] = uint16((p >> 20) & 1023)
		dst[o+3] = uint16((p >> 30) & 1023)
	}
	p := uint64(src[35]) | uint64(src[36])<<8 | uint64(src[37])<<16 | uint64(src[38])<<24 | uint64(src[39])<<32
	dst[28] = uint16(p & 1023)
	dst[29] = uint16((p >> 10) & 1023)
	dst[30] = uint16((p >> 20) & 1023)
	dst[31] = uint16((p >> 30) & 1023)
}

func unpackFOR4x32Scalar(dst *[32]int64, src *[16]uint8, base int64) {
	for i := range 16 {
		b := src[i]
		dst[2*i] = base + int64(b&0x0f)
		dst[2*i+1] = base + int64(b>>4)
	}
}

func unpackFOR8x32Scalar(dst *[32]int64, src *[32]uint8, base int64) {
	for i := 0; i < 32; i += 4 {
		dst[i] = base + int64(src[i])
		dst[i+1] = base + int64(src[i+1])
		dst[i+2] = base + int64(src[i+2])
		dst[i+3] = base + int64(src[i+3])
	}
}

func unpackFOR10x32Scalar(dst *[32]int64, src *[40]uint8, base int64) {
	var u [32]uint16
	unpackPacked10x32Scalar(&u, src)
	for i := 0; i < 32; i += 4 {
		dst[i] = base + int64(u[i])
		dst[i+1] = base + int64(u[i+1])
		dst[i+2] = base + int64(u[i+2])
		dst[i+3] = base + int64(u[i+3])
	}
}

func unpackFOR16x32Scalar(dst *[32]int64, src *[64]uint8, base int64) {
	for i := 0; i < 32; i += 4 {
		dst[i] = base + int64(binary.LittleEndian.Uint16(src[i*2:]))
		dst[i+1] = base + int64(binary.LittleEndian.Uint16(src[i*2+2:]))
		dst[i+2] = base + int64(binary.LittleEndian.Uint16(src[i*2+4:]))
		dst[i+3] = base + int64(binary.LittleEndian.Uint16(src[i*2+6:]))
	}
}

// Exported SIMD/scalar packed unpackers for callers reusing the batch kernels.

// Packed4MaxBelow reports whether all count 4-bit codes in data are strictly below limit.
func Packed4MaxBelow(data []byte, count, limit int) bool {
	return packed4MaxBelowSIMD(data, count, limit)
}

// UnpackPacked4x32 unpacks 32 4-bit unsigned codes from src into dst.
func UnpackPacked4x32(dst *[32]uint8, src *[16]uint8) { unpackPacked4x32SIMD(dst, src) }

// UnpackPacked7x16 unpacks 16 7-bit unsigned codes from src into dst.
func UnpackPacked7x16(dst *[16]uint16, src *[16]uint8) { unpackPacked7x16SIMD(dst, src) }

// UnpackPacked10x32 unpacks 32 10-bit unsigned codes from src into dst.
func UnpackPacked10x32(dst *[32]uint16, src *[40]uint8) { unpackPacked10x32SIMD(dst, src) }

// UnpackFOR4x32 unpacks 32 4-bit FOR values from src with base into dst.
func UnpackFOR4x32(dst *[32]int64, src *[16]uint8, base int64) { unpackFOR4x32SIMD(dst, src, base) }

// UnpackFOR8x32 unpacks 32 8-bit FOR values from src with base into dst.
func UnpackFOR8x32(dst *[32]int64, src *[32]uint8, base int64) { unpackFOR8x32SIMD(dst, src, base) }

// UnpackFOR10x32 unpacks 32 10-bit FOR values from src with base into dst.
func UnpackFOR10x32(dst *[32]int64, src *[40]uint8, base int64) { unpackFOR10x32SIMD(dst, src, base) }

// UnpackFOR16x32 unpacks 32 16-bit FOR values from src with base into dst.
func UnpackFOR16x32(dst *[32]int64, src *[64]uint8, base int64) { unpackFOR16x32SIMD(dst, src, base) }

// PackedMaxBelow reports whether all count width-bit unsigned values in data
// are strictly less than limit.
func PackedMaxBelow(data []byte, count, width, limit int) bool {
	if count <= 0 {
		return true
	}
	if width < 0 || width > 64 || limit <= 0 {
		return false
	}
	if uint64(len(data)) != (uint64(count)*uint64(width)+7)/8 {
		return false
	}
	if width == 0 {
		return true
	}
	if width <= 16 && limit >= 1<<width {
		return true
	}
	if width == 4 {
		return packed4MaxBelowSIMD(data, count, limit)
	}
	if width == 7 || width == 8 || width == 10 || width == 16 {
		_, maxCode, found, supported := compactstream.CountCompactPackedExtrema(data, count, width)
		return supported && (!found || maxCode < uint64(limit))
	}
	lim := uint64(limit)
	if width > 56 {
		for row := range count {
			if compactstream.ReadBits(data, row*width, width) >= lim {
				return false
			}
		}
		return true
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
		if reservoir&mask >= lim {
			return false
		}
		reservoir >>= uint(width)
		available -= width
	}
	return true
}

// ExactFront reports whether every value in a front-coded stream is a valid
// canonical int64 spelling (including intermediate restart values).
func ExactFront(v compactstream.View) bool {
	count := v.Count()
	if count == 0 {
		return true
	}
	blocks := (count + compactstream.RestartRows - 1) / compactstream.RestartRows
	if len(v.Data()) < 4*blocks {
		return false
	}
	var scratch [20]byte
	for block := range blocks {
		end := min((block+1)*compactstream.RestartRows, count) - 1
		if _, ok := walkFrontBlock(v, block, end, &scratch, true); !ok {
			return false
		}
	}
	return true
}

func exactSlow(v compactstream.View) bool {
	for row := 0; row < v.Count(); row++ {
		if _, ok := IntegerStreamValue(v, row); !ok {
			return false
		}
	}
	return true
}

// ExactDict validates a dictionary stream for canonical int64 values and
// optionally fills dstDict when every dictionary entry parses as an int64.
func ExactDict(v compactstream.View, dstDict *[256]int64) (valid, allExact bool) {
	dc := v.DictCount()
	if dc <= 0 || !PackedMaxBelow(v.Data(), v.Count(), int(v.Width()), dc) {
		return false, false
	}
	fill := dstDict != nil && dc <= len(dstDict)
	for id := range dc {
		raw, ok := v.DictionaryEntry(id)
		if !ok {
			return false, false
		}
		val, ok := CanonicalInt64Value(raw)
		if !ok {
			return exactSlow(v), false
		}
		if fill {
			dstDict[id] = val
		}
	}
	return true, true
}

// Exact reports whether every value in v decodes as an exact canonical int64.
func Exact(v compactstream.View) bool {
	if v.Kind() == compactstream.KindRankAffine {
		return v.RankAffineIsNumber()
	}
	if v.Count() < 0 {
		return false
	}
	if v.Count() == 0 {
		return true
	}
	switch v.Kind() {
	case compactstream.KindFOR:
		_, ok := ValidOrderedIntegerFOR(v)
		return ok
	case compactstream.KindDictionary:
		valid, _ := ExactDict(v, nil)
		return valid
	case compactstream.KindDelta:
		return ExactDeltaKind(v, false)
	case compactstream.KindDeltaPack:
		return ExactDeltaKind(v, true)
	case compactstream.KindPrefixInt:
		_, _, linear := v.BarePrefixIntegerArithmetic()
		return linear || exactSlow(v)
	case compactstream.KindFront:
		return ExactFront(v)
	default:
		return exactSlow(v)
	}
}
