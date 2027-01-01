package templatepage

import (
	"encoding/binary"
	"math"

	"github.com/thesyncim/vibecodec/bp128"
)

// partDictEntryAt returns the idx-th dictionary entry slice from a validated PartDict stream.
func (p *Page) partDictEntryAt(pd *PartDesc, idx int) []byte {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	// Compute entry offset by summing lengths (fast for short dicts; zero alloc).
	// For tight loops, callers use dictOffsets helper.
	off := int(pd.dictDataOff)
	for i := range idx {
		off += int(binary.LittleEndian.Uint16(stream[int(pd.dictLenOff)+i*2:]))
	}
	el := int(binary.LittleEndian.Uint16(stream[int(pd.dictLenOff)+idx*2:]))
	return stream[off : off+el]
}

// fillDictOffsets populates dst[:dc+1] with byte offsets relative to pd.dictDataOff.
func (p *Page) fillDictOffsets(pd *PartDesc, dst []uint32) []uint32 {
	dc := int(pd.dictCount)
	if cap(dst) < dc+1 {
		dst = make([]uint32, dc+1)
	} else {
		dst = dst[:dc+1]
	}
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	lenBase := int(pd.dictLenOff)
	var cur uint32
	for i := range dc {
		dst[i] = cur
		cur += uint32(binary.LittleEndian.Uint16(stream[lenBase+i*2:]))
	}
	dst[dc] = cur
	return dst
}

// dictEntryFromOffs returns entry idx using precomputed offsets from fillDictOffsets.
func (p *Page) dictEntryFromOffs(pd *PartDesc, offs []uint32, idx int) []byte {
	base := int(pd.StreamOff) + int(pd.dictDataOff)
	return p.raw[base+int(offs[idx]) : base+int(offs[idx+1])]
}

// appendPartValue appends the decoded textual representation of row subIdx from pd to dst.
func (p *Page) appendPartValue(dst []byte, pd *PartDesc, subIdx int, dictOffs []uint32) []byte {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		delta := unpackUint64At(stream[8:], subIdx, pd.BitWidth)
		val := pd.base + delta
		if pd.Param > 0 {
			return appendUintFixed(dst, val, int(pd.Param))
		}
		return appendUintCanonical(dst, val)

	case PartInt:
		delta := unpackUint64At(stream[8:], subIdx, pd.BitWidth)
		val := int64(pd.base + delta)
		return appendIntCanonical(dst, val)

	case PartDict:
		var code uint32
		if pd.BitWidth > 0 {
			var one [1]uint32
			bp128.UnpackSlice(stream[pd.dictCodeOff:], one[:], subIdx, 1, pd.BitWidth)
			code = one[0]
		}
		if len(dictOffs) > int(code)+1 {
			return append(dst, p.dictEntryFromOffs(pd, dictOffs, int(code))...)
		}
		return append(dst, p.partDictEntryAt(pd, int(code))...)

	case PartHex:
		w := int(pd.Param)
		digits := hexDigitsLower
		if pd.UpperHex() {
			digits = hexDigitsUpper
		}
		nibOff := uint64(subIdx) * uint64(w)
		for range w {
			byteIdx := nibOff >> 1
			var nib byte
			if nibOff&1 == 0 {
				nib = stream[byteIdx] >> 4
			} else {
				nib = stream[byteIdx] & 0x0F
			}
			dst = append(dst, digits[nib])
			nibOff++
		}
		return dst

	case PartRaw:
		if pd.Param > 0 {
			w := int(pd.Param)
			off := subIdx * w
			return append(dst, stream[off:off+w]...)
		}
		a := binary.LittleEndian.Uint32(stream[subIdx*4 : subIdx*4+4])
		b := binary.LittleEndian.Uint32(stream[(subIdx+1)*4 : (subIdx+1)*4+4])
		dataBase := int(pd.rawDataOff)
		return append(dst, stream[dataBase+int(a):dataBase+int(b)]...)

	default:
		return dst
	}
}

// templateIDAt returns (tplID, subIdx) for non-null row.
func (p *Page) templateIDAt(row int) (tplID int, subIdx int) {
	nonNullIdx := row
	if len(p.nullBitmap) > 0 {
		nonNullIdx = 0
		for r := range row {
			if !p.IsNull(r) {
				nonNullIdx++
			}
		}
	}
	if p.idBitWidth == 0 {
		return 0, nonNullIdx
	}
	var one [1]uint32
	bp128.UnpackSlice(p.idStream, one[:], nonNullIdx, 1, p.idBitWidth)
	tplID = int(one[0])
	// Count preceding non-null rows with the same tplID.
	var chunk [128]uint32
	for off := 0; off < nonNullIdx; off += len(chunk) {
		n := min(len(chunk), nonNullIdx-off)
		bp128.UnpackSlice(p.idStream, chunk[:n], off, n, p.idBitWidth)
		for i := range n {
			if int(chunk[i]) == tplID {
				subIdx++
			}
		}
	}
	return tplID, subIdx
}

// AppendRow appends the decoded bytes of row to dst without truncating dst,
// returning (out, isNull, err).
func (p *Page) AppendRow(row int, dst []byte) ([]byte, bool, error) {
	if row < 0 || row >= p.rowCount {
		return dst, false, ErrBounds
	}
	if p.IsNull(row) {
		return dst, true, nil
	}
	tplID, subIdx := p.templateIDAt(row)
	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	tpl := p.readTemplate(tplID, &litBuf, &partBuf)
	for i := range tpl.NumParts {
		dst = append(dst, tpl.Literals[i]...)
		dst = p.appendPartValue(dst, &tpl.Parts[i], subIdx, nil)
	}
	dst = append(dst, tpl.Literals[tpl.NumParts]...)
	return dst, false, nil
}

// partValueLen returns the exact decoded byte length of row subIdx from pd without allocating.
func (p *Page) partValueLen(pd *PartDesc, subIdx int) int {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		if pd.Param > 0 {
			return int(pd.Param)
		}
		delta := unpackUint64At(stream[8:], subIdx, pd.BitWidth)
		return uintDecimalLen(pd.base + delta)

	case PartInt:
		delta := unpackUint64At(stream[8:], subIdx, pd.BitWidth)
		val := int64(pd.base + delta)
		if val < 0 {
			if val == math.MinInt64 {
				return 1 + uintDecimalLen(uint64(1)<<63)
			}
			return 1 + uintDecimalLen(uint64(-val))
		}
		return uintDecimalLen(uint64(val))

	case PartDict:
		var code uint32
		if pd.BitWidth > 0 {
			var one [1]uint32
			bp128.UnpackSlice(stream[pd.dictCodeOff:], one[:], subIdx, 1, pd.BitWidth)
			code = one[0]
		}
		return int(binary.LittleEndian.Uint16(stream[int(pd.dictLenOff)+int(code)*2:]))

	case PartHex:
		return int(pd.Param)

	case PartRaw:
		if pd.Param > 0 {
			return int(pd.Param)
		}
		a := binary.LittleEndian.Uint32(stream[subIdx*4 : subIdx*4+4])
		b := binary.LittleEndian.Uint32(stream[(subIdx+1)*4 : (subIdx+1)*4+4])
		return int(b - a)

	default:
		return 0
	}
}

// RowLen returns the exact decoded byte length of row without allocating.
// NULL rows return (0, true, nil).
func (p *Page) RowLen(row int) (int, bool, error) {
	if row < 0 || row >= p.rowCount {
		return 0, false, ErrBounds
	}
	if p.IsNull(row) {
		return 0, true, nil
	}
	tplID, subIdx := p.templateIDAt(row)
	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	tpl := p.readTemplate(tplID, &litBuf, &partBuf)
	n := 0
	for i := range tpl.NumParts {
		n += len(tpl.Literals[i]) + p.partValueLen(&tpl.Parts[i], subIdx)
	}
	n += len(tpl.Literals[tpl.NumParts])
	return n, false, nil
}

// DecodeRow decodes a single row into dst[:0], returning (value, isNull, err).
func (p *Page) DecodeRow(row int, dst []byte) ([]byte, bool, error) {
	if row < 0 || row >= p.rowCount {
		return nil, false, ErrBounds
	}
	return p.AppendRow(row, dst[:0])
}

// AppendAdmittedRow appends row from an already-validated VTP1 page src to dst
// without running CRC/full-page validation or allocating a Page struct.
// Returns (out, isNull, err).
func AppendAdmittedRow(dst, src []byte, row int) ([]byte, bool, error) {
	if len(src) < HeaderSize || row < 0 {
		return dst, false, ErrBounds
	}
	flags := src[5]
	numTemplates := int(src[6])
	idBW := src[7]
	rowCount := int(binary.LittleEndian.Uint32(src[8:12]))
	if row >= rowCount || numTemplates == 0 || numTemplates > MaxTemplates {
		return dst, false, ErrBounds
	}
	pos := HeaderSize
	hasNulls := flags&flagHasNulls != 0
	var nullBitmap []byte
	nonNullCount := rowCount
	if hasNulls {
		nbLen := (rowCount + 7) >> 3
		if pos+nbLen > len(src) {
			return dst, false, ErrCorrupt
		}
		nullBitmap = src[pos : pos+nbLen]
		pos += nbLen
		if (nullBitmap[row>>3]>>(uint(row)&7))&1 != 0 {
			return dst, true, nil
		}
		nonNullCount = 0
		for r := range rowCount {
			if (nullBitmap[r>>3]>>(uint(r)&7))&1 == 0 {
				nonNullCount++
			}
		}
	}
	var idStream []byte
	if idBW > 0 {
		idLen := bp128.PackedBytes(nonNullCount, idBW)
		if pos+idLen > len(src) {
			return dst, false, ErrCorrupt
		}
		idStream = src[pos : pos+idLen]
		pos += idLen
	}
	nonNullIdx := row
	if hasNulls {
		nonNullIdx = 0
		for r := range row {
			if (nullBitmap[r>>3]>>(uint(r)&7))&1 == 0 {
				nonNullIdx++
			}
		}
	}
	tplID, subIdx := 0, nonNullIdx
	if idBW > 0 {
		var one [1]uint32
		bp128.UnpackSlice(idStream, one[:], nonNullIdx, 1, idBW)
		tplID = int(one[0])
		if tplID >= numTemplates {
			return dst, false, ErrCorrupt
		}
		subIdx = 0
		var chunk [128]uint32
		for off := 0; off < nonNullIdx; off += len(chunk) {
			n := min(len(chunk), nonNullIdx-off)
			bp128.UnpackSlice(idStream, chunk[:n], off, n, idBW)
			for i := range n {
				if int(chunk[i]) == tplID {
					subIdx++
				}
			}
		}
	}
	// Walk template entries up to tplID to find its offsets.
	var tplRows, numParts, lenOff, litDataOff, partsOff int
	for t := 0; t <= tplID; t++ {
		if pos+TemplateEntrySize > len(src) {
			return dst, false, ErrCorrupt
		}
		tplRows = int(binary.LittleEndian.Uint32(src[pos : pos+4]))
		numParts = int(src[pos+4])
		numLits := int(binary.LittleEndian.Uint16(src[pos+6 : pos+8]))
		pos += TemplateEntrySize
		lenOff = pos
		lenTableBytes := numLits * 2
		if pos+lenTableBytes > len(src) {
			return dst, false, ErrCorrupt
		}
		litTotal := 0
		for l := range numLits {
			litTotal += int(binary.LittleEndian.Uint16(src[pos+l*2 : pos+l*2+2]))
		}
		litDataOff = pos + lenTableBytes
		partsOff = litDataOff + litTotal
		pdBytes := numParts * PartDescSize
		if partsOff+pdBytes > len(src) {
			return dst, false, ErrCorrupt
		}
		pos = partsOff + pdBytes
	}
	if subIdx >= tplRows {
		return dst, false, ErrCorrupt
	}
	litCur := litDataOff
	for i := range numParts {
		ll := int(binary.LittleEndian.Uint16(src[lenOff+i*2 : lenOff+i*2+2]))
		dst = append(dst, src[litCur:litCur+ll]...)
		litCur += ll

		b := src[partsOff+i*PartDescSize : partsOff+(i+1)*PartDescSize]
		kind := PartKind(b[0])
		pFlags := b[1]
		param := binary.LittleEndian.Uint16(b[2:4])
		bw := b[4]
		sOff := int(binary.LittleEndian.Uint32(b[8:12]))
		sLen := int(binary.LittleEndian.Uint32(b[12:16]))
		stream := src[sOff : sOff+sLen]
		switch kind {
		case PartUint:
			base := binary.LittleEndian.Uint64(stream[:8])
			val := base + unpackUint64At(stream[8:], subIdx, bw)
			if param > 0 {
				dst = appendUintFixed(dst, val, int(param))
			} else {
				dst = appendUintCanonical(dst, val)
			}
		case PartInt:
			base := binary.LittleEndian.Uint64(stream[:8])
			val := int64(base + unpackUint64At(stream[8:], subIdx, bw))
			dst = appendIntCanonical(dst, val)
		case PartDict:
			dc := int(binary.LittleEndian.Uint16(stream[:2]))
			lenTableEnd := 2 + dc*2
			var dataLen uint32
			for d := range dc {
				dataLen += uint32(binary.LittleEndian.Uint16(stream[2+d*2 : 4+d*2]))
			}
			var code uint32
			if bw > 0 {
				var one [1]uint32
				bp128.UnpackSlice(stream[lenTableEnd+int(dataLen):], one[:], subIdx, 1, bw)
				code = one[0]
			}
			off := lenTableEnd
			for d := range int(code) {
				off += int(binary.LittleEndian.Uint16(stream[2+d*2 : 4+d*2]))
			}
			el := int(binary.LittleEndian.Uint16(stream[2+int(code)*2 : 4+int(code)*2]))
			dst = append(dst, stream[off:off+el]...)
		case PartHex:
			w := int(param)
			digits := hexDigitsLower
			if pFlags&partFlagUpperHex != 0 {
				digits = hexDigitsUpper
			}
			nibOff := uint64(subIdx) * uint64(w)
			for range w {
				byteIdx := nibOff >> 1
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[byteIdx] >> 4
				} else {
					nib = stream[byteIdx] & 0x0F
				}
				dst = append(dst, digits[nib])
				nibOff++
			}
		case PartRaw:
			if param > 0 {
				w := int(param)
				off := subIdx * w
				dst = append(dst, stream[off:off+w]...)
			} else {
				a := binary.LittleEndian.Uint32(stream[subIdx*4 : subIdx*4+4])
				b := binary.LittleEndian.Uint32(stream[(subIdx+1)*4 : (subIdx+1)*4+4])
				dataBase := (tplRows + 1) * 4
				dst = append(dst, stream[dataBase+int(a):dataBase+int(b)]...)
			}
		default:
			return dst, false, ErrCorrupt
		}
	}
	ll := int(binary.LittleEndian.Uint16(src[lenOff+numParts*2 : lenOff+(numParts+1)*2]))
	dst = append(dst, src[litCur:litCur+ll]...)
	return dst, false, nil
}

// DecodeAll decodes all rows into newly allocated slices (or reusing dst if large enough).
// NULL rows yield nil slices.
func (p *Page) DecodeAll(dst [][]byte) ([][]byte, error) {
	var arena []byte
	_, out, err := p.DecodeAllInto(arena, dst)
	return out, err
}

// DecodeAllInto decodes all rows into caller-owned arena and dst slices for
// zero-allocation warm full-page decoding. NULL rows produce nil entries in dst.
func (p *Page) DecodeAllInto(arena []byte, dst [][]byte) ([]byte, [][]byte, error) {
	n := p.rowCount
	if cap(dst) < n {
		dst = make([][]byte, n)
	} else {
		dst = dst[:n]
	}
	arena = arena[:0]
	if n == 0 {
		return arena, dst, nil
	}

	// Precompute dictionary offset tables once per template/part into a flat
	// stack buffer (spilling to heap only for unusually large combined dicts).
	var dictOffStack [2048]uint32
	offBuf := dictOffStack[:]
	offUsed := 0
	var dictOffs [MaxTemplates][MaxParts][]uint32
	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		for i := range tpl.NumParts {
			pd := &tpl.Parts[i]
			if pd.Kind == PartDict {
				need := int(pd.dictCount) + 1
				if offUsed+need <= len(offBuf) {
					dictOffs[t][i] = p.fillDictOffsets(pd, offBuf[offUsed:offUsed+need])
					offUsed += need
				} else {
					dictOffs[t][i] = p.fillDictOffsets(pd, nil)
				}
			}
		}
	}

	// Record start/end byte offsets inside arena so growth never invalidates slices.
	var startsStack, endsStack [4096]int
	var starts, ends []int
	if n <= len(startsStack) {
		starts = startsStack[:n]
		ends = endsStack[:n]
	} else {
		starts = make([]int, n)
		ends = make([]int, n)
	}
	var chunk [128]uint32
	chunkOff, chunkLen, chunkPos := 0, 0, 0
	var tplCursor [MaxTemplates]int
	nonNullIdx := 0

	cachedTplID := -1
	var cachedTpl Template

	for r := range n {
		if p.IsNull(r) {
			starts[r] = -1
			continue
		}
		var tplID int
		if p.idBitWidth > 0 {
			if chunkPos >= chunkLen {
				chunkLen = min(len(chunk), p.nonNullCount-chunkOff)
				bp128.UnpackSlice(p.idStream, chunk[:chunkLen], chunkOff, chunkLen, p.idBitWidth)
				chunkOff += chunkLen
				chunkPos = 0
			}
			tplID = int(chunk[chunkPos])
			chunkPos++
		}
		nonNullIdx++
		subIdx := tplCursor[tplID]
		tplCursor[tplID]++

		if tplID != cachedTplID {
			cachedTpl = p.readTemplate(tplID, &litBuf, &partBuf)
			cachedTplID = tplID
		}
		tpl := &cachedTpl
		s := len(arena)
		for i := range tpl.NumParts {
			arena = append(arena, tpl.Literals[i]...)
			arena = p.appendPartValue(arena, &tpl.Parts[i], subIdx, dictOffs[tplID][i])
		}
		arena = append(arena, tpl.Literals[tpl.NumParts]...)
		starts[r] = s
		ends[r] = len(arena)
	}
	_ = nonNullIdx

	for r := range n {
		if starts[r] < 0 {
			dst[r] = nil
		} else {
			dst[r] = arena[starts[r]:ends[r]]
		}
	}
	return arena, dst, nil
}
