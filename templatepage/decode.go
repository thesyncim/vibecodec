package templatepage

import (
	"encoding/binary"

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

// DecodeRow decodes a single row into dst[:0], returning (value, isNull, err).
func (p *Page) DecodeRow(row int, dst []byte) ([]byte, bool, error) {
	if row < 0 || row >= p.rowCount {
		return nil, false, ErrBounds
	}
	if p.IsNull(row) {
		return dst[:0], true, nil
	}
	tplID, subIdx := p.templateIDAt(row)
	tpl := &p.templates[tplID]
	out := dst[:0]
	for i := range tpl.NumParts {
		out = append(out, tpl.Literals[i]...)
		out = p.appendPartValue(out, &tpl.Parts[i], subIdx, nil)
	}
	out = append(out, tpl.Literals[tpl.NumParts]...)
	return out, false, nil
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
	for t := range int(p.numTemplates) {
		tpl := &p.templates[t]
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

		tpl := &p.templates[tplID]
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
