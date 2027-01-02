package columnbatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"slices"

	"github.com/thesyncim/vibedb-corpus/smartskip"
)

const (
	// WideSkipMagic identifies a CRC32C-protected inline WSK1 skip trailer.
	WideSkipMagic = "WSK1"
	// WideSkipVersion is the wire version of the WSK1 skip trailer.
	WideSkipVersion = uint8(1)
	// WideSkipHeaderBytes is magic(4) + ver(1) + flags(1) + colCount(2) + crc32c(4).
	WideSkipHeaderBytes = 12
	// WideSkipMaxBoundBytes caps truncated min/max byte prefixes stored in WSK1.
	WideSkipMaxBoundBytes = 64
	// WideSkipMaxInlineVTT1BytesPerCol caps each column's inline VTT1 filter size.
	WideSkipMaxInlineVTT1BytesPerCol = 8 << 10
	// WideSkipMaxTotalBytes caps the total WSK1 skip trailer size inside a <= 64 KiB leaf.
	WideSkipMaxTotalBytes = 56 << 10

	// Per-column descriptor flags inside WSK1.
	WideSkipFlagAllNull      uint8 = 1 << 0
	WideSkipFlagHasNull      uint8 = 1 << 1
	WideSkipFlagHasMinMax    uint8 = 1 << 2
	WideSkipFlagHasVTT1      uint8 = 1 << 3
	WideSkipFlagMaxTruncated uint8 = 1 << 4
	WideSkipAllColFlags            = WideSkipFlagAllNull | WideSkipFlagHasNull | WideSkipFlagHasMinMax | WideSkipFlagHasVTT1 | WideSkipFlagMaxTruncated
)

// ErrWideSkipCorrupt reports a malformed or CRC-mismatched WSK1 skip trailer.
var ErrWideSkipCorrupt = errors.New("columnbatch: corrupt WSK1 skip metadata")

var wideSkipCRCTable = crc32.MakeTable(crc32.Castagnoli)

type vsk1HashSet struct {
	slots   []uint64
	uniq    []uint64
	hasZero bool
}

func (s *vsk1HashSet) reset(minCap int) {
	size := 256
	for size < minCap {
		size <<= 1
	}
	if cap(s.slots) < size {
		s.slots = make([]uint64, size)
	} else {
		s.slots = s.slots[:size]
		clear(s.slots)
	}
	s.uniq = s.uniq[:0]
	s.hasZero = false
}

func (s *vsk1HashSet) add(h uint64) bool {
	if h == 0 {
		if s.hasZero {
			return false
		}
		s.hasZero = true
		s.uniq = append(s.uniq, 0)
		return true
	}
	mask := uint64(len(s.slots) - 1)
	idx := (h ^ (h >> 32)) & mask
	for {
		cur := s.slots[idx]
		if cur == h {
			return false
		}
		if cur == 0 {
			s.slots[idx] = h
			s.uniq = append(s.uniq, h)
			return true
		}
		idx = (idx + 1) & mask
	}
}

func hashBytesFNV64(b []byte) uint64 {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 1099511628211
	)
	h := fnvOffset64
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	h = (h ^ (h >> 30)) * 0xbf58476d1ce4e5b9
	h = (h ^ (h >> 27)) * 0x94d049bb133111eb
	return h ^ (h >> 31)
}

// WideSkipBuilder owns reusable scratch buffers for building WSK1 skip
// metadata and embedded VTT1 Binary-Fuse3 token/trigram filters. Only one
// caller may use a builder at a time. A call retains no input or dst views.
type WideSkipBuilder struct {
	vttScratch smartskip.VSK1TokenScratch
	tokSet     vsk1HashSet
	triSet     vsk1HashSet
	valSeen    []uint32
}

// Reset releases slice lengths while retaining backing capacities.
func (b *WideSkipBuilder) Reset() {
	b.tokSet.uniq = b.tokSet.uniq[:0]
	b.triSet.uniq = b.triSet.uniq[:0]
	b.vttScratch.Reset()
	b.valSeen = b.valSeen[:0]
}

// Bound temporary hash storage even for multi-megabyte cells. End a
// token window after the final ASCII token crossing its right boundary.
// Trigram windows overlap by two bytes so every trigram occurs once.
func (b *WideSkipBuilder) addTextHashes(value []byte, limit int) bool {
	var hashes [1024]uint64
	for s := value; len(s) > 0; {
		n := min(len(s), len(hashes))
		for n < len(s) {
			c := toLowerASCII(s[n])
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
				break
			}
			n++
		}
		for _, h := range smartskip.AppendValueTokenHashes(hashes[:0], s[:n]) {
			if b.tokSet.add(h) && len(b.tokSet.uniq)+len(b.triSet.uniq) > limit {
				return false
			}
		}
		s = s[n:]
	}
	for len(value) >= 3 {
		n := min(len(value)-2, len(hashes))
		for _, h := range smartskip.AppendValueTrigramHashes(hashes[:0], value[:n+2]) {
			if b.triSet.add(h) && len(b.tokSet.uniq)+len(b.triSet.uniq) > limit {
				return false
			}
		}
		value = value[n:]
	}
	return true
}

func (b *WideSkipBuilder) encodeColumnFilter(dst []byte, col *Column, rows, colVTTBudget int) ([]byte, bool) {
	if colVTTBudget <= smartskip.VTT1HeaderLen || rows <= 0 {
		return dst, false
	}
	var local WideSkipBuilder
	if b == nil {
		b = &local
	}
	maxSafeKeys := colVTTBudget - smartskip.VTT1HeaderLen
	minSlots := (maxSafeKeys + 1) * 2
	b.tokSet.reset(minSlots)
	b.triSet.reset(minSlots)

	valSlots := 1024
	for valSlots < rows*2 && valSlots < (1<<16) {
		valSlots <<= 1
	}
	if cap(b.valSeen) < valSlots {
		b.valSeen = make([]uint32, valSlots)
	}
	valSeen := b.valSeen[:valSlots]
	clear(valSeen)
	valMask := uint64(valSlots - 1)

	hasFold := false
	for r := 0; r < rows; r++ {
		if col.IsNull(r) {
			continue
		}
		s := col.Bytes(r)
		if len(s) > 0 {
			vh := hashBytesFNV64(s)
			slot := vh & valMask
			dup := false
			for step := 0; step < 8; step++ {
				ent := valSeen[slot]
				if ent == 0 {
					valSeen[slot] = uint32(r + 1)
					break
				}
				if bytes.Equal(col.Bytes(int(ent-1)), s) {
					dup = true
					break
				}
				slot = (slot + 1) & valMask
			}
			if dup {
				continue
			}
		}
		if !hasFold && smartskip.TextHasFoldToASCII(s) {
			hasFold = true
		}
		if !b.addTextHashes(s, maxSafeKeys) {
			return dst, false
		}
	}

	uniqTok := b.tokSet.uniq
	uniqTri := b.triSet.uniq
	if len(uniqTok) == 0 && len(uniqTri) == 0 {
		return dst, false
	}

	var (
		flags       uint8
		tokSegLen   uint32
		tokSegCount uint16
		tokSeed     uint32
		triSegLen   uint32
		triSegCount uint16
		triSeed     uint32
	)
	start := len(dst)
	dst = slices.Grow(dst, smartskip.VTT1HeaderLen)[:start+smartskip.VTT1HeaderLen]
	if len(uniqTok) > 0 {
		if fp, sl, sc, sd, ok := smartskip.BuildFuse8Filter(uniqTok, 0x544f4b4e, &b.vttScratch); ok {
			if len(dst)-start+len(fp) > colVTTBudget {
				return dst[:start], false
			}
			flags |= smartskip.VSK1TTFlagHasToken
			tokSegLen, tokSegCount, tokSeed = sl, sc, sd
			dst = append(dst, fp...)
		}
	}
	if len(uniqTri) > 0 {
		if fp, sl, sc, sd, ok := smartskip.BuildFuse8Filter(uniqTri, 0x54524947, &b.vttScratch); ok {
			if len(dst)-start+len(fp) > colVTTBudget {
				return dst[:start], false
			}
			flags |= smartskip.VSK1TTFlagHasTrigram
			triSegLen, triSegCount, triSeed = sl, sc, sd
			dst = append(dst, fp...)
		}
	}
	if hasFold {
		flags |= smartskip.VSK1TTFlagHasFoldToASCII
	}
	smartskip.FinalizeVTT1Header(dst, start, flags, tokSegLen, tokSegCount, tokSeed, triSegLen, triSegCount, triSeed)
	return dst, true
}

func (b *WideSkipBuilder) appendColumnFilter(dst []byte, start int, wb *WideBatch, ci int) []byte {
	budget := WideSkipMaxTotalBytes - (len(dst) - start) - 4
	for j := ci + 1; j < len(wb.Cols); j++ {
		budget -= 2
		switch wb.Cols[j].Type {
		case TypeBytes:
			budget -= 4 + 2*WideSkipMaxBoundBytes
		case TypeInt64, TypeDecimal, TypeFloat64:
			budget -= 16
		case TypeBool:
			budget -= 2
		}
	}
	budget = min(budget, WideSkipMaxInlineVTT1BytesPerCol)
	if budget <= smartskip.VTT1HeaderLen {
		return dst
	}
	at := len(dst)
	dst = binary.LittleEndian.AppendUint32(dst, 0)
	dst, fitted := b.encodeColumnFilter(dst, &wb.Cols[ci], wb.Rows, budget)
	size := len(dst) - at - 4
	if !fitted || size <= 0 || size > budget {
		return dst[:at]
	}
	binary.LittleEndian.PutUint32(dst[at:], uint32(size))
	return dst
}

// BuildMetaInto constructs a CRC32C-protected WSK1 skip trailer for wb,
// embedding VTT1 Binary-Fuse3 token+trigram filters for every TypeBytes column
// listed in skipTextCols. The caller owns dst and its appended output.
// A nil builder uses temporary filter scratch.
func (b *WideSkipBuilder) BuildMetaInto(dst []byte, wb *WideBatch, skipTextCols []int) ([]byte, error) {
	if wb == nil || wb.Rows < 0 || wb.Rows > MaxWideStripeRows || len(wb.Cols) == 0 || len(wb.Cols) > MaxBatchCols {
		return dst, ErrWideSkipCorrupt
	}
	numCols := len(wb.Cols)
	for i := range wb.Cols {
		if !wb.Cols[i].validShape(wb.Rows) {
			return dst, ErrWideSkipCorrupt
		}
	}
	var wantVTT [(MaxBatchCols + 63) / 64]uint64
	for _, ci := range skipTextCols {
		if ci >= 0 && ci < numCols && wb.Cols[ci].Type == TypeBytes {
			wantVTT[ci/64] |= 1 << (ci % 64)
		}
	}

	start := len(dst)
	tableEnd := WideSkipHeaderBytes + numCols*4
	dst = slices.Grow(dst, tableEnd)[:start+tableEnd]
	for ci := range numCols {
		relOff := len(dst) - start
		binary.LittleEndian.PutUint32(dst[start+WideSkipHeaderBytes+ci*4:], uint32(relOff))

		col := &wb.Cols[ci]
		var flags uint8
		hasNull := false
		if wb.Rows == 0 {
			flags |= WideSkipFlagAllNull
			dst = append(dst, uint8(col.Type), flags)
			continue
		}
		metaPos := len(dst)
		dst = append(dst, uint8(col.Type), 0)
		first := true
		switch col.Type {
		case TypeInt64, TypeDecimal:
			var minV, maxV int64
			for r := 0; r < wb.Rows; r++ {
				if col.IsNull(r) {
					hasNull = true
					continue
				}
				v := col.I64[r]
				if first {
					minV, maxV, first = v, v, false
				} else {
					minV = min(minV, v)
					maxV = max(maxV, v)
				}
			}
			if first {
				flags |= WideSkipFlagAllNull | WideSkipFlagHasNull
			} else {
				if hasNull {
					flags |= WideSkipFlagHasNull
				}
				flags |= WideSkipFlagHasMinMax
				dst = binary.LittleEndian.AppendUint64(dst, uint64(minV))
				dst = binary.LittleEndian.AppendUint64(dst, uint64(maxV))
			}
		case TypeFloat64:
			var minV, maxV float64
			hasNaN := false
			for r := 0; r < wb.Rows; r++ {
				if col.IsNull(r) {
					hasNull = true
					continue
				}
				v := col.F64[r]
				if math.IsNaN(v) {
					hasNaN = true
				} else if first {
					minV, maxV, first = v, v, false
				} else {
					// Preserve the sign of the first zero on equal bounds.
					if v < minV {
						minV = v
					}
					if v > maxV {
						maxV = v
					}
				}
			}
			if first && !hasNaN {
				flags |= WideSkipFlagAllNull | WideSkipFlagHasNull
			} else {
				if hasNull {
					flags |= WideSkipFlagHasNull
				}
				if !hasNaN {
					flags |= WideSkipFlagHasMinMax
					dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(minV))
					dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(maxV))
				}
			}
		case TypeBool:
			minB, maxB := uint8(1), uint8(0)
			for r := 0; r < wb.Rows; r++ {
				if col.IsNull(r) {
					hasNull = true
					continue
				}
				first = false
				if col.Bool(r) {
					maxB = 1
				} else {
					minB = 0
				}
			}
			if first {
				flags |= WideSkipFlagAllNull | WideSkipFlagHasNull
			} else {
				if hasNull {
					flags |= WideSkipFlagHasNull
				}
				flags |= WideSkipFlagHasMinMax
				dst = append(dst, minB, maxB)
			}
		case TypeBytes:
			var minB, maxB []byte
			for r := 0; r < wb.Rows; r++ {
				if col.IsNull(r) {
					hasNull = true
					continue
				}
				ref := col.Refs[r]
				if !col.containsRef(ref) {
					return dst[:start], ErrWideSkipCorrupt
				}
				off, n := UnpackRef(ref)
				v := col.Arena[off : off+n]
				if first {
					minB, maxB, first = v, v, false
				} else {
					if bytes.Compare(v, minB) < 0 {
						minB = v
					}
					if bytes.Compare(v, maxB) > 0 {
						maxB = v
					}
				}
			}
			if first {
				flags |= WideSkipFlagAllNull | WideSkipFlagHasNull
			} else {
				if hasNull {
					flags |= WideSkipFlagHasNull
				}
				if len(minB) > WideSkipMaxBoundBytes {
					minB = minB[:WideSkipMaxBoundBytes]
				}
				if len(maxB) > WideSkipMaxBoundBytes {
					maxB = maxB[:WideSkipMaxBoundBytes]
					flags |= WideSkipFlagMaxTruncated
				}
				flags |= WideSkipFlagHasMinMax
				dst = binary.LittleEndian.AppendUint16(dst, uint16(len(minB)))
				dst = append(dst, minB...)
				dst = binary.LittleEndian.AppendUint16(dst, uint16(len(maxB)))
				dst = append(dst, maxB...)
				if wantVTT[ci/64]&(1<<(ci%64)) != 0 {
					before := len(dst)
					dst = b.appendColumnFilter(dst, start, wb, ci)
					if len(dst) > before {
						flags |= WideSkipFlagHasVTT1
					}
				}
			}
		default:
			for r := 0; r < wb.Rows; r++ {
				if col.IsNull(r) {
					hasNull = true
				} else {
					first = false
				}
			}
			if first {
				flags |= WideSkipFlagAllNull
			}
			if hasNull {
				flags |= WideSkipFlagHasNull
			}
		}
		dst[metaPos+1] = flags
	}

	hdr := dst[start : start+WideSkipHeaderBytes]
	copy(hdr[0:4], WideSkipMagic)
	hdr[4] = WideSkipVersion
	hdr[5] = 0
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(numCols))
	crc := crc32.Checksum(dst[start+WideSkipHeaderBytes:], wideSkipCRCTable)
	binary.LittleEndian.PutUint32(hdr[8:12], crc)
	return dst, nil
}

// StripWideSkipVTT1Into copies a validated WSK1 skip trailer into dst with all
// embedded VTT1 filters removed while preserving null flags and min/max bounds.
func StripWideSkipVTT1Into(dst, src []byte, expectCols int) ([]byte, error) {
	if _, err := OpenWideSkipView(src, expectCols); err != nil {
		return dst, err
	}
	start := len(dst)
	tableEnd := WideSkipHeaderBytes + expectCols*4
	dst = slices.Grow(dst, tableEnd)[:start+tableEnd]
	for ci := range expectCols {
		relOff := len(dst) - start
		binary.LittleEndian.PutUint32(dst[start+WideSkipHeaderBytes+ci*4:], uint32(relOff))
		entryStart := int(binary.LittleEndian.Uint32(src[WideSkipHeaderBytes+ci*4:]))
		entryEnd := len(src)
		if ci+1 < expectCols {
			entryEnd = int(binary.LittleEndian.Uint32(src[WideSkipHeaderBytes+(ci+1)*4:]))
		}
		entry := src[entryStart:entryEnd]
		flags := entry[1]
		if flags&WideSkipFlagHasVTT1 == 0 {
			dst = append(dst, entry...)
			continue
		}
		pos := 2
		if flags&WideSkipFlagHasMinMax != 0 {
			minLen := int(binary.LittleEndian.Uint16(entry[pos : pos+2]))
			pos += 2 + minLen
			maxLen := int(binary.LittleEndian.Uint16(entry[pos : pos+2]))
			pos += 2 + maxLen
		}
		dst = append(dst, entry[0], flags&^WideSkipFlagHasVTT1)
		dst = append(dst, entry[2:pos]...)
	}
	hdr := dst[start : start+WideSkipHeaderBytes]
	copy(hdr[0:4], WideSkipMagic)
	hdr[4] = WideSkipVersion
	hdr[5] = 0
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(expectCols))
	crc := crc32.Checksum(dst[start+WideSkipHeaderBytes:], wideSkipCRCTable)
	binary.LittleEndian.PutUint32(hdr[8:12], crc)
	return dst, nil
}

// WideSkipView is a zero-copy, CRC32C-validated view over an inline WSK1 skip trailer.
type WideSkipView struct {
	raw      []byte
	colCount int
}

// AdmittedWideSkipView reopens a previously validated immutable WSK1 trailer
// without repeating the checksum or descriptor walk. The returned view borrows
// src until the owner releases the containing page. Use OpenWideSkipView on
// untrusted bytes.
func AdmittedWideSkipView(src []byte, expectCols int) (WideSkipView, bool) {
	if expectCols <= 0 || expectCols > MaxBatchCols || len(src) < WideSkipHeaderBytes+expectCols*4 ||
		string(src[:4]) != WideSkipMagic || src[4] != WideSkipVersion || src[5] != 0 ||
		int(binary.LittleEndian.Uint16(src[6:8])) != expectCols {
		return WideSkipView{}, false
	}
	return WideSkipView{raw: src[:len(src):len(src)], colCount: expectCols}, true
}

// OpenWideSkipView validates a WSK1 trailer. Keep src immutable for the
// lifetime of the returned view and all slices borrowed from it.
func OpenWideSkipView(src []byte, expectCols int) (WideSkipView, error) {
	view, ok := AdmittedWideSkipView(src, expectCols)
	if !ok || crc32.Checksum(src[WideSkipHeaderBytes:], wideSkipCRCTable) != binary.LittleEndian.Uint32(src[8:12]) {
		return WideSkipView{}, ErrWideSkipCorrupt
	}
	colCount := view.colCount
	tableEnd := WideSkipHeaderBytes + colCount*4
	prevOff := tableEnd
	for ci := range colCount {
		off := int(binary.LittleEndian.Uint32(src[WideSkipHeaderBytes+ci*4:]))
		if off != prevOff || off >= len(src) {
			return WideSkipView{}, ErrWideSkipCorrupt
		}
		end := len(src)
		if ci+1 < colCount {
			end = int(binary.LittleEndian.Uint32(src[WideSkipHeaderBytes+(ci+1)*4:]))
		}
		if end <= off || end > len(src) {
			return WideSkipView{}, ErrWideSkipCorrupt
		}
		if err := validateWideColSkipEntry(src[off:end]); err != nil {
			return WideSkipView{}, ErrWideSkipCorrupt
		}
		prevOff = end
	}
	if prevOff != len(src) {
		return WideSkipView{}, ErrWideSkipCorrupt
	}
	return view, nil
}

func validateWideColSkipEntry(entry []byte) error {
	if len(entry) < 2 {
		return ErrWideSkipCorrupt
	}
	colType := ColType(entry[0])
	flags := entry[1]
	if !colType.Valid() {
		return ErrWideSkipCorrupt
	}
	if flags&^WideSkipAllColFlags != 0 {
		return ErrWideSkipCorrupt
	}
	pos := 2
	if flags&WideSkipFlagAllNull != 0 {
		if flags&(WideSkipFlagHasMinMax|WideSkipFlagHasVTT1|WideSkipFlagMaxTruncated) != 0 || pos != len(entry) {
			return ErrWideSkipCorrupt
		}
		return nil
	}
	if flags&WideSkipFlagHasMinMax != 0 {
		switch colType {
		case TypeInt64, TypeDecimal:
			if pos+16 > len(entry) {
				return ErrWideSkipCorrupt
			}
			minV := int64(binary.LittleEndian.Uint64(entry[pos : pos+8]))
			maxV := int64(binary.LittleEndian.Uint64(entry[pos+8 : pos+16]))
			if minV > maxV {
				return ErrWideSkipCorrupt
			}
			pos += 16
		case TypeFloat64:
			if pos+16 > len(entry) {
				return ErrWideSkipCorrupt
			}
			minV := math.Float64frombits(binary.LittleEndian.Uint64(entry[pos : pos+8]))
			maxV := math.Float64frombits(binary.LittleEndian.Uint64(entry[pos+8 : pos+16]))
			if math.IsNaN(minV) || math.IsNaN(maxV) || minV > maxV {
				return ErrWideSkipCorrupt
			}
			pos += 16
		case TypeBool:
			if pos+2 > len(entry) {
				return ErrWideSkipCorrupt
			}
			if entry[pos] > 1 || entry[pos+1] > 1 || entry[pos] > entry[pos+1] {
				return ErrWideSkipCorrupt
			}
			pos += 2
		case TypeBytes:
			if pos+2 > len(entry) {
				return ErrWideSkipCorrupt
			}
			minLen := int(binary.LittleEndian.Uint16(entry[pos : pos+2]))
			pos += 2
			if minLen > WideSkipMaxBoundBytes || pos+minLen+2 > len(entry) {
				return ErrWideSkipCorrupt
			}
			minB := entry[pos : pos+minLen]
			pos += minLen
			maxLen := int(binary.LittleEndian.Uint16(entry[pos : pos+2]))
			pos += 2
			if maxLen > WideSkipMaxBoundBytes || pos+maxLen > len(entry) {
				return ErrWideSkipCorrupt
			}
			maxB := entry[pos : pos+maxLen]
			pos += maxLen
			if bytes.Compare(minB, maxB) > 0 {
				return ErrWideSkipCorrupt
			}
		default:
			return ErrWideSkipCorrupt
		}
	}
	if flags&WideSkipFlagHasVTT1 != 0 {
		if colType != TypeBytes || pos+4 > len(entry) {
			return ErrWideSkipCorrupt
		}
		vttLen := uint64(binary.LittleEndian.Uint32(entry[pos : pos+4]))
		pos += 4
		if vttLen == 0 || vttLen != uint64(len(entry)-pos) {
			return ErrWideSkipCorrupt
		}
		if _, err := smartskip.DecodeTokenTrigramFilter(entry[pos : pos+int(vttLen)]); err != nil {
			return ErrWideSkipCorrupt
		}
		pos += int(vttLen)
	}
	if pos != len(entry) {
		return ErrWideSkipCorrupt
	}
	return nil
}

// Raw returns the serialized WSK1 byte slice.
func (s WideSkipView) Raw() []byte { return s.raw }

// Valid reports whether s holds validated WSK1 skip metadata.
func (s WideSkipView) Valid() bool {
	return s.colCount > 0 && len(s.raw) >= WideSkipHeaderBytes
}

// ColCount returns the number of columns described by s.
func (s WideSkipView) ColCount() int { return s.colCount }

func (s WideSkipView) colSlice(col int) ([]byte, bool) {
	if col < 0 || col >= s.colCount || len(s.raw) < WideSkipHeaderBytes+s.colCount*4 {
		return nil, false
	}
	start := int(binary.LittleEndian.Uint32(s.raw[WideSkipHeaderBytes+col*4:]))
	end := len(s.raw)
	if col+1 < s.colCount {
		end = int(binary.LittleEndian.Uint32(s.raw[WideSkipHeaderBytes+(col+1)*4:]))
	}
	if start < 0 || end < start || end > len(s.raw) || end-start < 2 {
		return nil, false
	}
	return s.raw[start:end:end], true
}

// Int64Bounds returns the inline WSK1 min/max bounds and null flags for col.
func (s WideSkipView) Int64Bounds(col int) (minV, maxV int64, hasNull, allNull, ok bool) {
	e, valid := s.colSlice(col)
	if !valid {
		return 0, 0, false, false, false
	}
	flags := e[1]
	allNull = flags&WideSkipFlagAllNull != 0
	hasNull = allNull || flags&WideSkipFlagHasNull != 0
	if allNull {
		return 0, 0, true, true, true
	}
	ct := ColType(e[0])
	if (ct != TypeInt64 && ct != TypeDecimal) || flags&WideSkipFlagHasMinMax == 0 || len(e) < 18 {
		return 0, 0, hasNull, false, false
	}
	return int64(binary.LittleEndian.Uint64(e[2:10])), int64(binary.LittleEndian.Uint64(e[10:18])), hasNull, false, true
}

// CanSkipInt64Range reports whether lo <= col <= hi is provably disjoint from col.
func (s WideSkipView) CanSkipInt64Range(col int, lo, hi int64, hasLo, hasHi bool) bool {
	if hasLo && hasHi && lo > hi {
		return true
	}
	e, ok := s.colSlice(col)
	if !ok {
		return false
	}
	flags := e[1]
	if flags&WideSkipFlagAllNull != 0 {
		return true
	}
	ct := ColType(e[0])
	if (ct != TypeInt64 && ct != TypeDecimal) || flags&WideSkipFlagHasMinMax == 0 || len(e) < 18 {
		return false
	}
	minV := int64(binary.LittleEndian.Uint64(e[2:10]))
	maxV := int64(binary.LittleEndian.Uint64(e[10:18]))
	return (hasLo && maxV < lo) || (hasHi && minV > hi)
}

// CanSkipFloat64Range reports whether lo <= col <= hi is provably disjoint from col.
func (s WideSkipView) CanSkipFloat64Range(col int, lo, hi float64, hasLo, hasHi bool) bool {
	if (hasLo && math.IsNaN(lo)) || (hasHi && math.IsNaN(hi)) {
		return false
	}
	if hasLo && hasHi && lo > hi {
		return true
	}
	e, ok := s.colSlice(col)
	if !ok {
		return false
	}
	flags := e[1]
	if flags&WideSkipFlagAllNull != 0 {
		return true
	}
	if ColType(e[0]) != TypeFloat64 || flags&WideSkipFlagHasMinMax == 0 || len(e) < 18 {
		return false
	}
	minV := math.Float64frombits(binary.LittleEndian.Uint64(e[2:10]))
	maxV := math.Float64frombits(binary.LittleEndian.Uint64(e[10:18]))
	return (hasLo && maxV < lo) || (hasHi && minV > hi)
}

// CanSkipBoolEq reports whether col == target is provably absent from col.
func (s WideSkipView) CanSkipBoolEq(col int, target bool) bool {
	e, ok := s.colSlice(col)
	if !ok {
		return false
	}
	flags := e[1]
	if flags&WideSkipFlagAllNull != 0 {
		return true
	}
	if ColType(e[0]) != TypeBool || flags&WideSkipFlagHasMinMax == 0 || len(e) < 4 {
		return false
	}
	if target {
		return e[3] == 0
	}
	return e[2] == 1
}

// BytesMinMax returns the stored byte bounds and truncation/null flags for col.
func (s WideSkipView) BytesMinMax(col int) (minB, maxB []byte, maxTrunc, allNull, ok bool) {
	e, found := s.colSlice(col)
	if !found {
		return nil, nil, false, false, false
	}
	flags := e[1]
	if flags&WideSkipFlagAllNull != 0 {
		return nil, nil, false, true, true
	}
	if ColType(e[0]) != TypeBytes || flags&WideSkipFlagHasMinMax == 0 || len(e) < 4 {
		return nil, nil, false, false, false
	}
	minLen := int(binary.LittleEndian.Uint16(e[2:4]))
	pos := 4
	if pos+minLen+2 > len(e) {
		return nil, nil, false, false, false
	}
	minB = e[pos : pos+minLen : pos+minLen]
	pos += minLen
	maxLen := int(binary.LittleEndian.Uint16(e[pos : pos+2]))
	pos += 2
	if pos+maxLen > len(e) {
		return nil, nil, false, false, false
	}
	maxB = e[pos : pos+maxLen : pos+maxLen]
	return minB, maxB, flags&WideSkipFlagMaxTruncated != 0, false, true
}

// CanSkipBytesRange reports whether lo <= col <= hi is provably disjoint from col.
func (s WideSkipView) CanSkipBytesRange(col int, lo, hi []byte, hasLo, hasHi bool) bool {
	if hasLo && hasHi && bytes.Compare(lo, hi) > 0 {
		return true
	}
	minB, maxB, maxTrunc, allNull, ok := s.BytesMinMax(col)
	if !ok {
		return false
	}
	if allNull {
		return true
	}
	if hasHi && bytes.Compare(hi, minB) < 0 {
		return true
	}
	if hasLo {
		if !maxTrunc {
			if bytes.Compare(lo, maxB) > 0 {
				return true
			}
		} else if bytes.Compare(lo[:min(len(lo), len(maxB))], maxB) > 0 {
			return true
		}
	}
	return false
}

// CanSkipBytesEq reports whether col == val is provably absent from col.
func (s WideSkipView) CanSkipBytesEq(col int, val []byte) bool {
	return s.CanSkipBytesRange(col, val, val, true, true)
}

func (s WideSkipView) vttView(col int) (smartskip.VSK1TokenTrigramView, bool, bool) {
	e, ok := s.colSlice(col)
	if !ok {
		return smartskip.VSK1TokenTrigramView{}, false, false
	}
	flags := e[1]
	if flags&WideSkipFlagAllNull != 0 {
		return smartskip.VSK1TokenTrigramView{}, true, true
	}
	if ColType(e[0]) != TypeBytes || flags&WideSkipFlagHasVTT1 == 0 {
		return smartskip.VSK1TokenTrigramView{}, false, false
	}
	pos := 2
	if flags&WideSkipFlagHasMinMax != 0 {
		if pos+2 > len(e) {
			return smartskip.VSK1TokenTrigramView{}, false, false
		}
		pos += 2 + int(binary.LittleEndian.Uint16(e[pos:pos+2]))
		if pos+2 > len(e) {
			return smartskip.VSK1TokenTrigramView{}, false, false
		}
		pos += 2 + int(binary.LittleEndian.Uint16(e[pos:pos+2]))
	}
	if pos+4 > len(e) {
		return smartskip.VSK1TokenTrigramView{}, false, false
	}
	vttLen := int(binary.LittleEndian.Uint32(e[pos : pos+4]))
	pos += 4
	if vttLen <= 0 || vttLen != len(e)-pos {
		return smartskip.VSK1TokenTrigramView{}, false, false
	}
	v, err := smartskip.DecodeTokenTrigramFilter(e[pos : pos+vttLen])
	if err != nil {
		return smartskip.VSK1TokenTrigramView{}, false, false
	}
	return v, false, true
}

// extractLikePrefix returns the unescaped literal prefix before the first
// unescaped '%' or '_' wildcard. Zero-alloc when pattern contains no '\' or
// fits in buf.
func extractLikePrefix(buf, pattern []byte) []byte {
	hasEsc := false
	end := len(pattern)
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c == '%' || c == '_' {
			end = i
			break
		}
		if c == '\\' && i+1 < len(pattern) {
			hasEsc = true
			i++
		}
	}
	if !hasEsc {
		return pattern[:end]
	}
	out := buf[:0]
	for i := 0; i < end && len(out) < cap(buf); i++ {
		c := pattern[i]
		if c == '\\' && i+1 < len(pattern) {
			i++
			c = pattern[i]
		}
		out = append(out, c)
	}
	return out
}

// CanSkipLike reports whether SQL LIKE/ILIKE pattern is provably unmatched by col.
func (s WideSkipView) CanSkipLike(col int, pattern []byte, caseInsensitive bool) bool {
	if !caseInsensitive {
		var pfxBuf [256]byte
		pfx := extractLikePrefix(pfxBuf[:], pattern)
		if len(pfx) > 0 {
			minB, _, _, allNull, ok := s.BytesMinMax(col)
			if ok {
				if allNull {
					return true
				}
				cut := len(pfx) - 1
				for cut >= 0 && pfx[cut] == 0xFF {
					cut--
				}
				if cut >= 0 {
					var hiBuf [256]byte
					if cut+1 <= len(hiBuf) {
						copy(hiBuf[:cut+1], pfx[:cut+1])
						hiBuf[cut]++
						if bytes.Compare(hiBuf[:cut+1], minB) <= 0 {
							return true
						}
					} else {
						c := bytes.Compare(pfx[:cut], minB[:min(len(minB), cut)])
						if c < 0 || (c == 0 && len(minB) > cut && minB[cut] >= pfx[cut]+1) {
							return true
						}
					}
				}
				if s.CanSkipBytesRange(col, pfx, pfx, true, false) {
					return true
				}
			}
		}
	}
	v, allNull, ok := s.vttView(col)
	if !ok {
		return false
	}
	if allNull {
		return true
	}
	return !smartskip.TokenTrigramMayContainLike(v, pattern, caseInsensitive)
}

// CanSkipTokens reports whether col provably cannot contain all given ASCII tokens.
func (s WideSkipView) CanSkipTokens(col int, tokens [][]byte) bool {
	v, allNull, ok := s.vttView(col)
	if !ok {
		return false
	}
	if allNull {
		return len(tokens) > 0
	}
	return !smartskip.TokenTrigramMayContainTokens(v, tokens)
}

// HasVTT1 reports whether col carries an embedded VTT1 token+trigram filter.
func (s WideSkipView) HasVTT1(col int) bool {
	_, _, ok := s.vttView(col)
	return ok
}
