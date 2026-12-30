package compactprimary

import (
	"encoding/binary"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
)

// canonicalDecimalPairU16 packs two ASCII digits "00".."99" in little-endian uint16s.
var canonicalDecimalPairU16 = func() (out [100]uint16) {
	for i := range 100 {
		out[i] = uint16('0'+i/10) | uint16('0'+i%10)<<8
	}
	return
}()

// canonicalDigits1000 packs 1..3 ASCII digits for v in [0, 1000):
// low 24 bits hold the digits in little-endian byte order, top 8 bits hold the
// length (1, 2, or 3).
var canonicalDigits1000 = func() (out [1000]uint32) {
	for v := range 1000 {
		switch {
		case v < 10:
			out[v] = uint32('0'+v) | 1<<24
		case v < 100:
			out[v] = uint32('0'+v/10) | uint32('0'+v%10)<<8 | 2<<24
		default:
			out[v] = uint32('0'+v/100) | uint32('0'+(v/10)%10)<<8 | uint32('0'+v%10)<<16 | 3<<24
		}
	}
	return
}()

// canonicalDigits1000Pad3 packs exactly 3 zero-padded ASCII digits in
// little-endian byte order.
var canonicalDigits1000Pad3 = func() (out [1000]uint32) {
	for v := range 1000 {
		out[v] = uint32('0'+v/100) | uint32('0'+(v/10)%10)<<8 | uint32('0'+v%10)<<16
	}
	return
}()

// compactDateFourYear maps a day offset within a March-based 4-year cycle to
// packed (yearOffset<<9 | month<<5 | day).
var compactDateFourYear = func() (days [1461]uint16) {
	monthDays := [12]int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	year, month, day := 0, 3, 1
	for i := range days {
		days[i] = uint16(year<<9 | month<<5 | day)
		limit := monthDays[month-1]
		if month == 2 && year%4 == 0 {
			limit++
		}
		day++
		if day > limit {
			day = 1
			month++
			if month > 12 {
				month = 1
				year++
			}
		}
	}
	return
}()

// compactDateTail6 packs "-MM-DD\"" (7 bytes) for each day offset in the
// 4-year March-based cycle alongside its year offset in bits 56..63.
var compactDateTail6 = func() (out [1461]uint64) {
	for i, packed := range compactDateFourYear {
		yr := uint64(packed >> 9)
		m := int(packed>>5) & 15
		d := int(packed) & 31
		out[i] = uint64('-') |
			uint64('0'+m/10)<<8 | uint64('0'+m%10)<<16 |
			uint64('-')<<24 |
			uint64('0'+d/10)<<32 | uint64('0'+d%10)<<40 |
			uint64('"')<<48 |
			yr<<56
	}
	return
}()

// compactDateYearPrefix packs "\"YYYY" in bytes 0..4 for years 1900..2103.
var compactDateYearPrefix = func() (out [204]uint64) {
	for i := range len(out) {
		y := 1900 + i
		out[i] = uint64('"') |
			uint64('0'+y/1000)<<8 |
			uint64('0'+(y/100)%10)<<16 |
			uint64('0'+(y/10)%10)<<24 |
			uint64('0'+y%10)<<32
	}
	return
}()

// ContiguousAlphabetBase returns alpha[0]+1 when alpha is a non-empty strictly
// contiguous byte sequence, or 0 otherwise.
func ContiguousAlphabetBase(alpha []byte) uint16 {
	if len(alpha) == 0 || int(alpha[len(alpha)-1])-int(alpha[0]) != len(alpha)-1 {
		return 0
	}
	base := alpha[0]
	for k := 1; k < len(alpha)-1; k++ {
		if alpha[k] != base+byte(k) {
			return 0
		}
	}
	return uint16(base) + 1
}

// WriteCompactDate1900 writes exact 12 bytes "\"YYYY-MM-DD\"" into dst[:12]
// for ordinals in 1900-03-01..2099-12-31 (694020..767008).
func WriteCompactDate1900(dst []byte, ordinal int32) {
	_ = dst[11]
	d := uint64(ordinal - 694020)
	cycle := (d * 2939745) >> 32
	packed := compactDateTail6[d-cycle*1461]
	yr := compactDateYearPrefix[cycle*4+(packed>>56)]
	binary.LittleEndian.PutUint64(dst, yr|packed<<40)
	binary.LittleEndian.PutUint32(dst[8:], uint32(packed>>24))
}

// WriteCompactDate12Fast writes exact 12 bytes "\"YYYY-MM-DD\"" into dst[:12].
func WriteCompactDate12Fast(dst []byte, ordinal int32) {
	_ = dst[11]
	if uint32(ordinal-694020) < 767009-694020 {
		WriteCompactDate1900(dst, ordinal)
		return
	}
	WriteCompactDate12Slow(dst, ordinal)
}

// WriteCompactDate12Slow writes exact 12 bytes "\"YYYY-MM-DD\"" into dst[:12]
// for arbitrary Gregorian ordinals outside 1900-03-01..2099-12-31.
func WriteCompactDate12Slow(dst []byte, ordinal int32) {
	_ = dst[11]
	z := int(ordinal) - 60
	var era int
	var day uint
	if z >= 0 {
		era = int(uint(z) / 146097)
		day = uint(z) - uint(era)*146097
	} else {
		era = -1
		day = uint(z + 146097)
	}
	day += min(day/36524, 3)
	cycle := day / 1461
	packed := compactDateTail6[day-cycle*1461]
	year := uint(era*400 + int(cycle)*4 + int(packed>>56))
	cent := year / 100
	dst[0] = '"'
	binary.LittleEndian.PutUint16(dst[1:], canonicalDecimalPairU16[cent])
	binary.LittleEndian.PutUint16(dst[3:], canonicalDecimalPairU16[year-cent*100])
	binary.LittleEndian.PutUint32(dst[5:], uint32(packed))
	binary.LittleEndian.PutUint16(dst[9:], uint16(packed>>32))
	dst[11] = '"'
}

// WriteCanonicalUint6Fast writes v (0 <= v < 1_000_000) into dst (cap >= 7)
// using table lookup and magic reciprocal multiply.
func WriteCanonicalUint6Fast(dst []byte, v uint64) int {
	if v < 1000 {
		p := canonicalDigits1000[v]
		binary.LittleEndian.PutUint32(dst, p)
		return int(p >> 24)
	}
	q := (v * 274877907) >> 38
	p := canonicalDigits1000[q]
	n := int(p >> 24)
	binary.LittleEndian.PutUint32(dst, p)
	binary.LittleEndian.PutUint32(dst[n:], canonicalDigits1000Pad3[v-q*1000])
	return n + 3
}

// WriteCanonicalUint9Fast writes v (0 <= v < 1_000_000_000) into dst (cap >= 10).
func WriteCanonicalUint9Fast(dst []byte, v uint64) int {
	if v < 1_000_000 {
		return WriteCanonicalUint6Fast(dst, v)
	}
	hi := v / 1_000_000
	rem := v - hi*1_000_000
	mid := rem / 1000
	p := canonicalDigits1000[hi]
	n := int(p >> 24)
	binary.LittleEndian.PutUint32(dst, p)
	binary.LittleEndian.PutUint32(dst[n:], canonicalDigits1000Pad3[mid])
	binary.LittleEndian.PutUint32(dst[n+3:], canonicalDigits1000Pad3[rem-mid*1000])
	return n + 6
}

// WriteCanonicalIntFast writes signed decimal v into dst (requires at least
// 20 bytes for arbitrary int64, or 7 bytes for 0 <= v < 1_000_000).
func WriteCanonicalIntFast(dst []byte, v int64) int {
	if uint64(v) < 1_000_000 {
		return WriteCanonicalUint6Fast(dst, uint64(v))
	}
	return WriteCanonicalIntSlow(dst, v)
}

// WriteCanonicalIntSlow writes signed decimal v into dst for values outside
// [0, 1_000_000).
func WriteCanonicalIntSlow(dst []byte, v int64) int {
	if v < 0 && v > -1_000_000 {
		dst[0] = '-'
		return 1 + WriteCanonicalUint6Fast(dst[1:], uint64(-v))
	}
	if v >= 0 {
		if v < 1_000_000_000 {
			return WriteCanonicalUint9Fast(dst, uint64(v))
		}
		return len(strconv.AppendUint(dst[:0], uint64(v), 10))
	}
	if v > -1_000_000_000 {
		dst[0] = '-'
		return 1 + WriteCanonicalUint9Fast(dst[1:], uint64(-v))
	}
	return len(strconv.AppendInt(dst[:0], v, 10))
}

// WriteFixedUint8Fast writes v (< 100_000_000) as 8 zero-padded ASCII digits.
func WriteFixedUint8Fast(dst []byte, v uint32) {
	_ = dst[7]
	hi := v / 10_000
	lo := v - hi*10_000
	a := hi / 100
	c := lo / 100
	binary.LittleEndian.PutUint16(dst[0:], canonicalDecimalPairU16[a])
	binary.LittleEndian.PutUint16(dst[2:], canonicalDecimalPairU16[hi-a*100])
	binary.LittleEndian.PutUint16(dst[4:], canonicalDecimalPairU16[c])
	binary.LittleEndian.PutUint16(dst[6:], canonicalDecimalPairU16[lo-c*100])
}

// WriteFixedUint9Fast writes v (< 1_000_000_000) as 9 zero-padded ASCII digits.
func WriteFixedUint9Fast(dst []byte, v uint32) {
	_ = dst[8]
	if v < 100_000_000 {
		dst[0] = '0'
		WriteFixedUint8Fast(dst[1:], v)
		return
	}
	top := v / 100_000_000
	dst[0] = byte('0' + top)
	WriteFixedUint8Fast(dst[1:], v-top*100_000_000)
}

// CompactBitMask returns a mask with the lowest width bits set.
func CompactBitMask(width uint8) uint64 {
	if width == 0 {
		return 0
	}
	if width >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << uint(width)) - 1
}

var scanPow10 = [7]int64{1, 10, 100, 1_000, 10_000, 100_000, 1_000_000}

// AffineNoPad reports whether a padded affine hole never requires leading zeros
// across [startVal, endVal], enabling the unpadded canonical uint6 emitter.
func AffineNoPad(pad, width uint8, startVal, endVal int64) bool {
	if pad == 0 {
		return startVal >= 0 && startVal < 1_000_000 && endVal >= 0 && endVal < 1_000_000
	}
	if width == 0 || width > 6 {
		return false
	}
	lo := scanPow10[width-1]
	hi := scanPow10[width]
	return startVal >= lo && startVal < hi && endVal >= lo && endVal < hi
}

// SafeBitOrdinalLimit returns the maximum ordinal where an 8-byte unaligned
// load at ordinal*width bits stays within dataLen.
func SafeBitOrdinalLimit(dataLen, width int) int32 {
	if width == 0 {
		return 1<<31 - 1
	}
	if dataLen < 8 {
		return 0
	}
	return int32(((dataLen-8)*8)/width + 1)
}

// ScanBinarySearchExc16 searches count sorted stride-byte exception entries
// keyed by a leading little-endian uint16 ordinal.
func ScanBinarySearchExc16(exc []byte, stride, count, ordinal int) (int, bool) {
	lo, hi := 0, count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int(binary.LittleEndian.Uint16(exc[mid*stride:])) < ordinal {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < count && int(binary.LittleEndian.Uint16(exc[lo*stride:])) == ordinal {
		return lo * stride, true
	}
	return 0, false
}

// ScanAppendPaddedUint writes non-negative value at out[pos:] with optional
// fixed-width zero padding.
func ScanAppendPaddedUint(out []byte, pos int, value int64, pad, width uint8) (int, bool) {
	digits := pos
	if pad != 0 && width == 8 && value < 100_000_000 {
		WriteFixedUint8Fast(out[pos:], uint32(value))
		return pos + 8, true
	}
	if value < 1_000_000 {
		pos += WriteCanonicalUint6Fast(out[pos:], uint64(value))
	} else {
		pos += WriteCanonicalIntSlow(out[pos:], value)
	}
	if pad != 0 && width != 8 {
		w := int(width)
		n := pos - digits
		if n > w {
			return pos, false
		}
		if n < w {
			gap := w - n
			copy(out[digits+gap:pos+gap], out[digits:pos])
			for at := digits; at < digits+gap; at++ {
				out[at] = '0'
			}
			pos += gap
		}
	}
	return pos, true
}

// ScanReadBitsWord reads a width-bit value at bit offset ordinal*width using
// an 8-byte fast path when within bounds.
func ScanReadBitsWord(data []byte, ordinal, width int, mask uint64) (uint64, bool) {
	if width == 0 {
		return 0, true
	}
	bitPos := ordinal * width
	byteAt := bitPos >> 3
	if byteAt+8 <= len(data) {
		return (binary.LittleEndian.Uint64(data[byteAt:]) >> uint(bitPos&7)) & mask, true
	}
	return ScanReadBitsAt(data, bitPos, width)
}

// ScanExtDeltaState tracks sequential restart-framed delta decoding state.
type ScanExtDeltaState struct {
	Next   int
	Cursor int
	Value  int64
	Width  int
	Mask   uint64
}

// DecodeRestartStep decodes ordinal (which must equal st.Next) from a
// restart-framed varint or bit-packed zigzag delta stream.
func (st *ScanExtDeltaState) DecodeRestartStep(
	data []byte,
	tableOff, ordinal int,
	packed bool,
) bool {
	if ordinal != st.Next {
		return false
	}
	if ordinal%compactstream.RestartRows == 0 {
		block := ordinal / compactstream.RestartRows
		at := tableOff + block*4
		if len(data)-at < 4 {
			return false
		}
		st.Cursor = int(binary.LittleEndian.Uint32(data[at:]))
		hdr := 8
		if packed {
			hdr = 9
		}
		if len(data)-st.Cursor < hdr {
			return false
		}
		st.Value = int64(binary.LittleEndian.Uint64(data[st.Cursor:]))
		if packed {
			st.Width = int(data[st.Cursor+8])
			if st.Width > 64 {
				return false
			}
			st.Mask = CompactBitMask(uint8(st.Width))
		}
		st.Cursor += hdr
	} else if packed {
		u, ok := ScanReadBitsWord(data[st.Cursor:], ordinal%compactstream.RestartRows-1, st.Width, st.Mask)
		if !ok {
			return false
		}
		st.Value += int64(u>>1) ^ -int64(u&1)
	} else {
		u, n, ok := compactstream.ReadUvarint(data[st.Cursor:])
		if !ok {
			return false
		}
		st.Cursor += n
		st.Value += int64(u>>1) ^ -int64(u&1)
	}
	st.Next = ordinal + 1
	return true
}

// PackCrossFDTable packs up to 64 static-prefix + dictionary-entry fragments
// into fixed-stride (16, 32, or 64 byte) slots at skelBuf[skelUsed:].
func PackCrossFDTable(
	skelBuf []byte,
	skelUsed, pos int,
	static, dictDir, dictData []byte,
	dictCount, maxStaticEntry int,
) (pad uint8, off uint16, nextSkel int) {
	if dictCount > 64 || skelUsed < pos {
		return 0, 0, skelUsed
	}
	var stride int
	switch {
	case maxStaticEntry <= 15:
		pad, stride = 1, 16
	case maxStaticEntry <= 31:
		pad, stride = 2, 32
	case maxStaticEntry <= 63:
		pad, stride = 3, 64
	default:
		return 0, 0, skelUsed
	}
	if skelUsed+dictCount*stride+1 > len(skelBuf) {
		return 0, 0, skelUsed
	}
	base := skelUsed
	prevD := 0
	for id := range dictCount {
		curEnd := int(binary.LittleEndian.Uint16(dictDir[id*2:]))
		p := base + id*stride
		el := copy(skelBuf[p+1:p+stride], static)
		el += copy(skelBuf[p+1+el:p+stride], dictData[prevD:curEnd])
		skelBuf[p] = byte(el)
		prevD = curEnd
	}
	return pad, uint16(base), base + dictCount*stride
}

// DecodeAlphabet8 unpacks 8 width-bit alphabet codes from packed into dst8,
// using base+code when alpha is nil or alpha[code] otherwise.
func DecodeAlphabet8(dst8 []byte, packed uint64, width int, mask uint64, alphaLen int, base byte, alpha []byte) bool {
	u := uint(width)
	var codes [8]int
	hi := 0
	for k := range 8 {
		c := int((packed >> (uint(k) * u)) & mask)
		codes[k] = c
		if c > hi {
			hi = c
		}
	}
	if hi >= alphaLen {
		return false
	}
	if alpha == nil {
		for k := range 8 {
			dst8[k] = base + byte(codes[k])
		}
	} else {
		for k := range 8 {
			dst8[k] = alpha[codes[k]]
		}
	}
	return true
}

// ReadAlphabetCode reads a single width-bit alphabet symbol code at bit and
// verifies it is strictly less than alphaLen.
func ReadAlphabetCode(data []byte, bit, width int, mask uint64, alphaLen int) (uint64, bool) {
	if byteAt := bit >> 3; byteAt+8 <= len(data) {
		c := (binary.LittleEndian.Uint64(data[byteAt:]) >> uint(bit&7)) & mask
		return c, c < uint64(alphaLen)
	}
	c, ok := ScanReadBitsAt(data, bit, width)
	return c, ok && c < uint64(alphaLen)
}
