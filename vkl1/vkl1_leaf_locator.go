package vkl1

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
)

const (
	// MinBlocks skips the ephemeral locator on small leaves where pure binary
	// search already finishes in <= 3-4 restart-block probes.
	MinBlocks = 16

	// MaxMidErr is the maximum tolerated error (in restart blocks) on the
	// 3-point linearity check (first, mid, last). Skewed leaves mark the cached
	// model disabled so subsequent lookups go straight to binary search.
	MaxMidErr = 2

	// MaxPrefixBytes caps the cached common key prefix length.
	MaxPrefixBytes = 16
	// MaxDecimalDigits caps the decimal digit run length parsed as uint64.
	MaxDecimalDigits = 18

	// StateEmpty indicates no leaf has been fitted into the model yet.
	StateEmpty uint8 = 0
	// StateActive indicates the fitted model is usable for block prediction.
	StateActive uint8 = 1
	// StateDisabled indicates the cached leaf failed linearity or was disabled.
	StateDisabled uint8 = 2

	// ModeRaw maps the first 8 post-prefix bytes as a big-endian uint64.
	ModeRaw uint8 = 0
	// ModeDecimal maps a fixed-width ASCII decimal run as uint64.
	ModeDecimal uint8 = 1
	// ModeAlphabet maps a fixed-width packed alphabet sequence in base AlphaN.
	ModeAlphabet uint8 = 2
)

// LeafModel is a 100% pointer-free (noscan), ephemeral intra-leaf restart
// block predictor suitable for caching inside per-reader scratch state. It
// requires zero extra bytes on disk and zero heap allocations.
//
// Soundness never depends on cache-tag uniqueness or model accuracy: every
// lookup probes the predicted restart block directly on the live leaf and
// falls back to exponential/galloping + binary search on any mismatch, so even
// adversarial skew or a colliding leaf produces the exact lower-bound rank.
type LeafModel struct {
	// Lightweight cache identity tag (zero pointers).
	dataLen  uint32
	rows     uint32
	firstOff uint32
	lastOff  uint32
	kind     uint8

	State    uint8
	Mode     uint8
	Skip     uint8
	DigitLen uint8
	_        [7]byte

	Base   uint64
	Slope  uint64 // 0 when active indicates exact step-1 integer mapping
	AlphaN uint64 // alphabet length when Mode == ModeAlphabet
	prefix [MaxPrefixBytes]byte
}

// Matches reports whether m was fitted against a leaf matching the given tag.
func (m *LeafModel) Matches(dataLen, rows int, firstOff, lastOff uint32, kind uint8) bool {
	return m.State != StateEmpty &&
		m.dataLen == uint32(dataLen) &&
		m.rows == uint32(rows) &&
		m.firstOff == firstOff &&
		m.lastOff == lastOff &&
		m.kind == kind
}

// SetTag resets m to StateDisabled with the given leaf cache tag.
func (m *LeafModel) SetTag(dataLen, rows int, firstOff, lastOff uint32, kind uint8) {
	*m = LeafModel{
		dataLen:  uint32(dataLen),
		rows:     uint32(rows),
		firstOff: firstOff,
		lastOff:  lastOff,
		kind:     kind,
		State:    StateDisabled,
	}
}

// FitThreePoint fits a linear predictor from first, mid, and last key values
// and marks m active iff the midpoint prediction error is <= MaxMidErr blocks.
func (m *LeafModel) FitThreePoint(baseVal, midVal, topVal uint64, midBlock, numBlocks int, mode uint8) bool {
	if numBlocks < MinBlocks || midBlock <= 0 || midBlock >= numBlocks-1 {
		return false
	}
	if topVal <= baseVal || midVal < baseVal || midVal > topVal {
		return false
	}
	span := topVal - baseVal
	lastBlock := uint64(numBlocks - 1)
	var slope uint64
	if span == lastBlock {
		slope = 0
	} else if span > lastBlock {
		q, rem := bits.Div64(lastBlock, 0, span)
		if q == 0 {
			return false
		}
		if rem != 0 && q < math.MaxUint64 {
			q++
		}
		slope = q
	} else {
		return false
	}
	m.Base = baseVal
	m.Slope = slope
	m.Mode = mode
	predMid := m.Predict(midVal, numBlocks)
	d := predMid - midBlock
	if d < 0 {
		d = -d
	}
	if d > MaxMidErr {
		m.State = StateDisabled
		return false
	}
	m.State = StateActive
	return true
}

// Predict returns the clamped restart block estimate in [0, count-1] for val.
func (m *LeafModel) Predict(val uint64, count int) int {
	if count <= 1 || val <= m.Base {
		return 0
	}
	d := val - m.Base
	if m.Slope == 0 {
		if d >= uint64(count-1) {
			return count - 1
		}
		return int(d)
	}
	p, _ := bits.Mul64(d, m.Slope)
	if p >= uint64(count-1) {
		return count - 1
	}
	return int(p)
}

// ParseDecimal parses an ASCII decimal byte slice up to MaxDecimalDigits.
func ParseDecimal(s []byte) (uint64, bool) {
	if len(s) > MaxDecimalDigits {
		return 0, false
	}
	return parseASCIIDecimal(s)
}

// PackWindow packs up to 8 bytes of s in big-endian order (zero-padded right).
func PackWindow(s []byte) uint64 {
	if len(s) >= 8 {
		return binary.BigEndian.Uint64(s[:8])
	}
	var buf [8]byte
	copy(buf[:], s)
	return binary.BigEndian.Uint64(buf[:])
}

// FitFront fits m against a front-coded restart-block key stream.
func (m *LeafModel) FitFront(data []byte, rows, numBlocks int, firstOff, lastOff uint32) bool {
	m.SetTag(len(data), rows, firstOff, lastOff, CompactStreamFront)
	if numBlocks < MinBlocks {
		return false
	}
	midBlock := numBlocks >> 1
	k0, ok0 := ReadFrontRestartKey(data, 0)
	kMid, okM := ReadFrontRestartKey(data, midBlock)
	kLast, okL := ReadFrontRestartKey(data, numBlocks-1)
	if !ok0 || !okM || !okL {
		return false
	}
	skip := 0
	limit := min(len(k0), len(kLast), MaxPrefixBytes)
	for skip < limit && k0[skip] == kLast[skip] {
		skip++
	}
	if len(kMid) < skip || (skip > 0 && !bytes.Equal(kMid[:skip], k0[:skip])) {
		return false
	}
	m.Skip = uint8(skip)
	copy(m.prefix[:skip], k0[:skip])

	t0, tMid, tLast := k0[skip:], kMid[skip:], kLast[skip:]
	dLen := 0
	for dLen < len(t0) && dLen < MaxDecimalDigits && t0[dLen] >= '0' && t0[dLen] <= '9' {
		dLen++
	}
	if dLen >= 1 && len(tMid) >= dLen && len(tLast) >= dLen {
		v0, ok0 := ParseDecimal(t0[:dLen])
		vM, okM := ParseDecimal(tMid[:dLen])
		vL, okL := ParseDecimal(tLast[:dLen])
		if ok0 && okM && okL && v0 < vL {
			m.DigitLen = uint8(dLen)
			if m.FitThreePoint(v0, vM, vL, midBlock, numBlocks, ModeDecimal) {
				return true
			}
		}
	}
	return m.FitThreePoint(PackWindow(t0), PackWindow(tMid), PackWindow(tLast), midBlock, numBlocks, ModeRaw)
}

// MapFrontKey maps key into m's uint64 prediction domain when its prefix matches.
func (m *LeafModel) MapFrontKey(key []byte) (uint64, bool) {
	skip := int(m.Skip)
	if len(key) < skip {
		return 0, false
	}
	if skip > 0 {
		if skip == 1 {
			if key[0] != m.prefix[0] {
				return 0, false
			}
		} else if !bytes.Equal(key[:skip], m.prefix[:skip]) {
			return 0, false
		}
	}
	tail := key[skip:]
	if m.Mode == ModeDecimal {
		dLen := int(m.DigitLen)
		if len(tail) < dLen {
			return 0, false
		}
		return ParseDecimal(tail[:dLen])
	}
	return PackWindow(tail), true
}

// ReadRestartUvarint reads the leading uvarint at restart block's offset in data.
func ReadRestartUvarint(data []byte, block int) (val uint64, next int, ok bool) {
	off := block * 4
	if off+4 > len(data) {
		return 0, 0, false
	}
	cursor := int(binary.LittleEndian.Uint32(data[off:]))
	if cursor < 0 || cursor >= len(data) {
		return 0, 0, false
	}
	if b := data[cursor]; b < 0x80 {
		return uint64(b), cursor + 1, true
	}
	l, n, valid := readCompactUvarint(data[cursor:])
	if !valid {
		return 0, 0, false
	}
	return l, cursor + n, true
}

// ReadFrontRestartKey returns the full restart key at block in a front-coded stream.
func ReadFrontRestartKey(data []byte, block int) ([]byte, bool) {
	l, cursor, ok := ReadRestartUvarint(data, block)
	if !ok || l > uint64(len(data)-cursor) {
		return nil, false
	}
	return data[cursor : cursor+int(l)], true
}

// CompareFrontRestartKey compares the restart key at block against key.
func CompareFrontRestartKey(data []byte, block int, key []byte) (int, bool) {
	head, ok := ReadFrontRestartKey(data, block)
	if !ok {
		return 0, false
	}
	return bytes.Compare(head, key), true
}

// GallopLowerBound verifies pred via cmpFn and falls back to exponential
// galloping + binary search on any mismatch. Returns (row, true, true) on exact
// restart-key hit, (block, false, true) for the lower-bound block, or
// (0, false, false) on corrupt data.
func GallopLowerBound(numBlocks, pred int, cmpFn func(block int) (int, bool)) (int, bool, bool) {
	cmp, valid := cmpFn(pred)
	if !valid {
		return 0, false, false
	}
	if cmp == 0 {
		return pred * compactStreamRestart, true, true
	}
	var lo, hi int
	if cmp < 0 {
		if pred == numBlocks-1 {
			return numBlocks, false, true
		}
		nextCmp, valid := cmpFn(pred + 1)
		if !valid {
			return 0, false, false
		}
		if nextCmp == 0 {
			return (pred + 1) * compactStreamRestart, true, true
		}
		if nextCmp > 0 {
			return pred + 1, false, true
		}
		lo = pred + 2
		step := 2
		hi = lo + step
		for hi < numBlocks {
			hc, valid := cmpFn(hi)
			if !valid {
				return 0, false, false
			}
			if hc == 0 {
				return hi * compactStreamRestart, true, true
			}
			if hc > 0 {
				break
			}
			lo = hi + 1
			step <<= 1
			hi = lo + step
		}
		hi = min(hi, numBlocks)
	} else {
		if pred == 0 {
			return 0, false, true
		}
		prevCmp, valid := cmpFn(pred - 1)
		if !valid {
			return 0, false, false
		}
		if prevCmp == 0 {
			return (pred - 1) * compactStreamRestart, true, true
		}
		if prevCmp < 0 {
			return pred, false, true
		}
		hi = pred - 1
		step := 2
		lo = hi - step
		for lo >= 0 {
			lc, valid := cmpFn(lo)
			if !valid {
				return 0, false, false
			}
			if lc == 0 {
				return lo * compactStreamRestart, true, true
			}
			if lc < 0 {
				lo++
				break
			}
			hi = lo
			step <<= 1
			lo = hi - step
		}
		lo = max(lo, 0)
	}
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		mc, valid := cmpFn(mid)
		if !valid {
			return 0, false, false
		}
		if mc == 0 {
			return mid * compactStreamRestart, true, true
		}
		if mc < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, false, true
}

// LocateFrontBlock locates the lower-bound restart block using m when active,
// verifying directly against the live leaf and galloping on any miss.
// Returns (-1, false, false) when key falls outside m's shared prefix.
func LocateFrontBlock(data []byte, numBlocks int, key []byte, m *LeafModel) (int, bool, bool) {
	val, ok := m.MapFrontKey(key)
	if !ok {
		return -1, false, false
	}
	return GallopLowerBound(numBlocks, m.Predict(val, numBlocks), func(block int) (int, bool) {
		return CompareFrontRestartKey(data, block, key)
	})
}

// EncodeAlphabetKey maps a fixed-width symbol sequence into a strictly
// order-preserving base-alphaLen uint64 when it fits without overflow.
func EncodeAlphabetKey(codes []byte, alphaLen uint64) (uint64, bool) {
	if len(codes) == 0 || alphaLen < 2 {
		return 0, false
	}
	maxAcc := (uint64(1)<<62 - 1) / alphaLen
	var acc uint64
	for _, c := range codes {
		if uint64(c) >= alphaLen || acc > maxAcc {
			return 0, false
		}
		acc = acc*alphaLen + uint64(c)
	}
	return acc, true
}

// EncodeAlphabetPacked maps a fixed-width packed symbol sequence at bitPos into
// a strictly order-preserving base-alphaLen uint64 when it fits without overflow.
func EncodeAlphabetPacked(data []byte, dataBits, bitPos, length, symWidth int, symMask, alphaLen uint64) (uint64, bool) {
	if length <= 0 || alphaLen < 2 || bitPos+length*symWidth > dataBits {
		return 0, false
	}
	maxAcc := (uint64(1)<<62 - 1) / alphaLen
	var acc uint64
	for i := 0; i < length; i++ {
		c := compactReadBits(data, bitPos+i*symWidth, symWidth) & symMask
		if c >= alphaLen || acc > maxAcc {
			return 0, false
		}
		acc = acc*alphaLen + c
	}
	return acc, true
}

// ReadAlphaRestartMeta parses the restart-block header of an alphabet-packed stream.
func ReadAlphaRestartMeta(data []byte, rows, block int) (base uint64, lengthWidth, lengthBytes, headerEnd, bitPos int, firstLen int, ok bool) {
	var next int
	base, next, ok = ReadRestartUvarint(data, block)
	if !ok || next >= len(data) {
		return 0, 0, 0, 0, 0, 0, false
	}
	lengthWidth = int(data[next])
	rowsInBlock := min(compactStreamRestart, rows-block*compactStreamRestart)
	lengthBytes = (rowsInBlock*lengthWidth + 7) / 8
	headerEnd = next + 1
	if lengthBytes > len(data)-headerEnd {
		return 0, 0, 0, 0, 0, 0, false
	}
	length := base
	if lengthWidth != 0 {
		length += compactReadBits(data, headerEnd*8, lengthWidth)
	}
	if length > CommonPrimaryLeafMaxExtentBytes {
		return 0, 0, 0, 0, 0, 0, false
	}
	return base, lengthWidth, lengthBytes, headerEnd, (headerEnd + lengthBytes) * 8, int(length), true
}

// FitAlpha fits m against a CompactStreamAlphabet restart-block stream.
func (m *LeafModel) FitAlpha(data []byte, dataBits, rows, numBlocks, symWidth int, symMask, alphaLen uint64, firstOff, lastOff uint32) bool {
	m.SetTag(len(data), rows, firstOff, lastOff, CompactStreamAlphabet)
	if numBlocks < MinBlocks || alphaLen < 2 {
		return false
	}
	midBlock := numBlocks >> 1
	_, _, _, _, bp0, l0, ok0 := ReadAlphaRestartMeta(data, rows, 0)
	_, _, _, _, bpM, lM, okM := ReadAlphaRestartMeta(data, rows, midBlock)
	_, _, _, _, bpL, lL, okL := ReadAlphaRestartMeta(data, rows, numBlocks-1)
	if !ok0 || !okM || !okL || l0 <= 0 || l0 != lM || l0 != lL {
		return false
	}
	v0, ok0 := EncodeAlphabetPacked(data, dataBits, bp0, l0, symWidth, symMask, alphaLen)
	vM, okM := EncodeAlphabetPacked(data, dataBits, bpM, lM, symWidth, symMask, alphaLen)
	vL, okL := EncodeAlphabetPacked(data, dataBits, bpL, lL, symWidth, symMask, alphaLen)
	if !ok0 || !okM || !okL {
		return false
	}
	m.DigitLen = uint8(l0)
	m.AlphaN = alphaLen
	return m.FitThreePoint(v0, vM, vL, midBlock, numBlocks, ModeAlphabet)
}

// CompareAlphaRestart compares the restart key at block in an alphabet-packed
// stream against the target word/codes.
func CompareAlphaRestart(
	data []byte, dataBits, rows, block, targetLen, symWidth int,
	symMask, alphaLen uint64, useWord bool, targetWord, wordMask uint64, codes []byte,
) (int, bool) {
	_, _, _, _, bitPos, length, ok := ReadAlphaRestartMeta(data, rows, block)
	if !ok {
		return 0, false
	}
	if useWord && length == targetLen {
		return cmpAlphabetWord(data, dataBits, bitPos, targetLen, symWidth, uint(symWidth), symMask, alphaLen, wordMask, targetWord, codes)
	}
	return cmpAlphabetCodes(data, dataBits, bitPos, length, symWidth, symMask, alphaLen, codes)
}

// LocateAlphaBlock locates the lower-bound restart block in a
// CompactStreamAlphabet stream using m with direct live-leaf verification and
// exponential galloping fallback.
func LocateAlphaBlock(
	data []byte, dataBits, rows, numBlocks, targetLen, symWidth int,
	symMask, alphaLen uint64, useWord bool, targetWord, wordMask uint64, codes []byte,
	targetVal uint64, m *LeafModel,
) (int, bool, bool) {
	return GallopLowerBound(numBlocks, m.Predict(targetVal, numBlocks), func(block int) (int, bool) {
		return CompareAlphaRestart(data, dataBits, rows, block, targetLen, symWidth, symMask, alphaLen, useWord, targetWord, wordMask, codes)
	})
}
