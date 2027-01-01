package templatepage

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/thesyncim/vibecodec/bp128"
	"github.com/thesyncim/vibekit/crc32c"
)

// computePageCRC computes the Castagnoli CRC-32C covering header [0:20] and body [24:].
func computePageCRC(page []byte) uint32 {
	c := crc32c.Update(0, page[:20])
	return crc32c.Update(c, page[HeaderSize:])
}

// Validate performs full fail-closed validation of a VTP1 page without retaining it.
func Validate(src []byte) error {
	var p Page
	return OpenInto(&p, src)
}

// Open validates src fail-closed and returns a zero-copy Page view referencing src.
func Open(src []byte) (*Page, error) {
	p := new(Page)
	if err := OpenInto(p, src); err != nil {
		return nil, err
	}
	return p, nil
}

// OpenInto validates src fail-closed and populates dst in place with zero heap allocations.
func OpenInto(dst *Page, src []byte) error {
	if len(src) < HeaderSize || len(src) > MaxPageBytes {
		return ErrCorrupt
	}
	if src[0] != Magic[0] || src[1] != Magic[1] || src[2] != Magic[2] || src[3] != Magic[3] {
		return ErrCorrupt
	}
	if src[4] != FormatVersion {
		return ErrCorrupt
	}
	flags := src[5]
	if flags&^flagHasNulls != 0 {
		return ErrCorrupt
	}
	numTemplates := src[6]
	idBW := src[7]
	if numTemplates == 0 || numTemplates > MaxTemplates {
		return ErrCorrupt
	}
	wantIDBW := uint8(bits.Len8(numTemplates - 1))
	if idBW != wantIDBW {
		return ErrCorrupt
	}
	rowCountU32 := binary.LittleEndian.Uint32(src[8:12])
	if rowCountU32 > MaxPageRows {
		return ErrCorrupt
	}
	rowCount := int(rowCountU32)
	origBaseline := binary.LittleEndian.Uint32(src[12:16])
	initEncoded := binary.LittleEndian.Uint32(src[16:20])
	storedCRC := binary.LittleEndian.Uint32(src[20:24])
	if initEncoded < HeaderSize || initEncoded > MaxPageBytes {
		return ErrCorrupt
	}
	if computePageCRC(src) != storedCRC {
		return ErrCorrupt
	}

	pos := HeaderSize
	hasNulls := flags&flagHasNulls != 0
	var nullBitmap []byte
	nullCount := 0
	if hasNulls {
		if rowCount == 0 {
			return ErrCorrupt
		}
		nbLen := (rowCount + 7) >> 3
		if pos+nbLen > len(src) {
			return ErrCorrupt
		}
		nullBitmap = src[pos : pos+nbLen]
		pos += nbLen
		// Validate unused high bits in the final null bitmap byte are strictly zero.
		rem := rowCount & 7
		if rem != 0 {
			mask := ^byte((1 << uint(rem)) - 1)
			if nullBitmap[nbLen-1]&mask != 0 {
				return ErrCorrupt
			}
		}
		for _, b := range nullBitmap {
			nullCount += bits.OnesCount8(b)
		}
		if nullCount == 0 || nullCount > rowCount {
			return ErrCorrupt
		}
	}
	nonNullCount := rowCount - nullCount

	// Template ID stream (omitted when numTemplates == 1, idBW == 0).
	var idStream []byte
	var idCounts [MaxTemplates]int
	if idBW > 0 {
		idLen := bp128.PackedBytes(nonNullCount, idBW)
		if pos+idLen > len(src) {
			return ErrCorrupt
		}
		idStream = src[pos : pos+idLen]
		pos += idLen
		if !bp128.ValidatePadding(idStream, nonNullCount, idBW) {
			return ErrCorrupt
		}
		// Verify every template ID is in [0, numTemplates) and tally counts.
		var chunk [128]uint32
		for off := 0; off < nonNullCount; off += len(chunk) {
			n := min(len(chunk), nonNullCount-off)
			bp128.UnpackSlice(idStream, chunk[:n], off, n, idBW)
			for i := range n {
				id := chunk[i]
				if id >= uint32(numTemplates) {
					return ErrCorrupt
				}
				idCounts[id]++
			}
		}
	} else {
		idCounts[0] = nonNullCount
	}

	// Parse template directory and literal tables + part descriptors.
	litCursor := 0
	partCursor := 0
	totalTplRows := uint64(0)
	var templates [MaxTemplates]Template
	var tplMeta [MaxTemplates]templateMeta

	for t := range int(numTemplates) {
		if pos+TemplateEntrySize > len(src) {
			return ErrCorrupt
		}
		tplRowsU32 := binary.LittleEndian.Uint32(src[pos : pos+4])
		numParts := int(src[pos+4])
		reserved := src[pos+5]
		numLits := int(binary.LittleEndian.Uint16(src[pos+6 : pos+8]))
		pos += TemplateEntrySize
		if reserved != 0 || numParts > MaxParts || numLits != numParts+1 {
			return ErrCorrupt
		}
		if tplRowsU32 > uint32(nonNullCount) {
			return ErrCorrupt
		}
		if int(tplRowsU32) != idCounts[t] {
			return ErrCorrupt
		}
		// Empty pages may contain 1 empty 0-part template with 0 rows; otherwise require > 0.
		if tplRowsU32 == 0 && !(nonNullCount == 0 && numTemplates == 1 && numParts == 0) {
			return ErrCorrupt
		}
		totalTplRows += uint64(tplRowsU32)

		// Literal length table.
		lenTableBytes := numLits * 2
		if pos+lenTableBytes > len(src) {
			return ErrCorrupt
		}
		lits := dst.litBuf[litCursor : litCursor+numLits]
		litCursor += numLits
		var litTotal uint64
		for l := range numLits {
			ll := uint64(binary.LittleEndian.Uint16(src[pos+l*2 : pos+l*2+2]))
			litTotal += ll
		}
		litDataStart := pos + lenTableBytes
		if uint64(len(src)-litDataStart) < litTotal {
			return ErrCorrupt
		}
		cur := litDataStart
		for l := range numLits {
			ll := int(binary.LittleEndian.Uint16(src[pos+l*2 : pos+l*2+2]))
			lits[l] = src[cur : cur+ll]
			cur += ll
		}
		pos = cur

		// Part descriptors.
		pdBytes := numParts * PartDescSize
		if pos+pdBytes > len(src) {
			return ErrCorrupt
		}
		parts := dst.partBuf[partCursor : partCursor+numParts]
		partCursor += numParts
		for i := range numParts {
			b := src[pos : pos+PartDescSize]
			pos += PartDescSize
			kind := PartKind(b[0])
			pFlags := b[1]
			param := binary.LittleEndian.Uint16(b[2:4])
			bw := b[4]
			pRes := b[5]
			pRes2 := binary.LittleEndian.Uint16(b[6:8])
			sOff := binary.LittleEndian.Uint32(b[8:12])
			sLen := binary.LittleEndian.Uint32(b[12:16])
			sCap := binary.LittleEndian.Uint32(b[16:20])
			if pRes != 0 || pRes2 != 0 {
				return ErrCorrupt
			}
			if kind < PartUint || kind > PartRaw {
				return ErrCorrupt
			}
			if kind == PartHex {
				if pFlags&^partFlagUpperHex != 0 {
					return ErrCorrupt
				}
			} else if pFlags != 0 {
				return ErrCorrupt
			}
			if sLen > sCap {
				return ErrCorrupt
			}
			parts[i] = PartDesc{
				Kind:      kind,
				Flags:     pFlags,
				Param:     param,
				BitWidth:  bw,
				StreamOff: sOff,
				StreamLen: sLen,
				StreamCap: sCap,
			}
		}

		tplMeta[t] = templateMeta{
			rowCount: int(tplRowsU32),
			numParts: numParts,
			litOff:   litCursor - numLits,
			partOff:  partCursor - numParts,
		}
		templates[t] = Template{
			RowCount: int(tplRowsU32),
			NumParts: numParts,
			Literals: lits,
			Parts:    parts,
		}
	}
	if totalTplRows != uint64(nonNullCount) {
		return ErrCorrupt
	}

	// Validate stream region contiguity, zero slack, canonical split rules,
	// and per-part payloads.
	streamsStart := uint64(pos)
	curOff := streamsStart
	for t := range int(numTemplates) {
		tpl := &templates[t]
		for i := range tpl.NumParts {
			pd := &tpl.Parts[i]
			if uint64(pd.StreamOff) != curOff {
				return ErrCorrupt
			}
			if uint64(pd.StreamCap) > uint64(len(src))-curOff {
				return ErrCorrupt
			}
			activeEnd := curOff + uint64(pd.StreamLen)
			capEnd := curOff + uint64(pd.StreamCap)
			// Verify slack bytes are strictly zero.
			for j := activeEnd; j < capEnd; j++ {
				if src[j] != 0 {
					return ErrCorrupt
				}
			}
			stream := src[curOff:activeEnd]
			var nextLit []byte
			isLast := i == tpl.NumParts-1
			if !isLast {
				nextLit = tpl.Literals[i+1]
			}
			if err := validatePart(pd, tpl.RowCount, stream, nextLit, isLast); err != nil {
				return err
			}
			curOff = capEnd
		}
	}
	if curOff != uint64(len(src)) {
		return ErrCorrupt
	}

	// Populate Page view.
	dst.raw = src
	dst.flags = flags
	dst.numTemplates = numTemplates
	dst.idBitWidth = idBW
	dst.rowCount = rowCount
	dst.nonNullCount = nonNullCount
	dst.nullCount = nullCount
	dst.origBaseline = origBaseline
	dst.initEncoded = initEncoded
	dst.nullBitmap = nullBitmap
	dst.idStream = idStream
	dst.streamsStart = uint32(streamsStart)
	dst.tplMeta = tplMeta
	return nil
}

func validatePart(pd *PartDesc, rows int, stream []byte, nextLit []byte, isLast bool) error {
	switch pd.Kind {
	case PartUint:
		if pd.Param > MaxDigitWidth || pd.BitWidth > 64 {
			return ErrCorrupt
		}
		// Canonical single-way split: var-width uint cannot be followed by a
		// literal starting with a digit or an empty literal (adjacent slot).
		if pd.Param == 0 && !isLast {
			if len(nextLit) == 0 || isASCIIDigit(nextLit[0]) {
				return ErrCorrupt
			}
		}
		if len(stream) < 8 {
			return ErrCorrupt
		}
		pd.base = binary.LittleEndian.Uint64(stream[:8])
		packed := stream[8:]
		if !validatePackedUint64Padding(packed, rows, pd.BitWidth) {
			return ErrCorrupt
		}
		// Bounds/overflow check: base + delta must not overflow uint64, and if
		// fixed-width Param > 0, base + delta must fit in Param decimal digits.
		var maxAllowed uint64 = math.MaxUint64
		if pd.Param > 0 && pd.Param < 20 {
			maxAllowed = pow10[pd.Param] - 1
		}
		if pd.base > maxAllowed {
			return ErrCorrupt
		}
		if rows == 0 {
			return nil
		}
		if pd.BitWidth == 0 {
			return nil
		}
		// Fast O(1) check when max possible (1<<bw - 1) fits without overflow.
		if pd.BitWidth < 64 {
			maxDelta := (uint64(1) << uint(pd.BitWidth)) - 1
			sum, carry := bits.Add64(pd.base, maxDelta, 0)
			if carry == 0 && sum <= maxAllowed {
				return nil
			}
		}
		// Otherwise verify every row's delta explicitly.
		for r := range rows {
			d := unpackUint64At(packed, r, pd.BitWidth)
			v, carry := bits.Add64(pd.base, d, 0)
			if carry != 0 || v > maxAllowed {
				return ErrCorrupt
			}
		}
		return nil

	case PartInt:
		if pd.Param != 0 || pd.BitWidth > 64 {
			return ErrCorrupt
		}
		// Canonical split: signed int cannot be followed by empty literal or digit.
		if !isLast {
			if len(nextLit) == 0 || isASCIIDigit(nextLit[0]) {
				return ErrCorrupt
			}
		}
		if len(stream) < 8 {
			return ErrCorrupt
		}
		pd.base = binary.LittleEndian.Uint64(stream[:8])
		packed := stream[8:]
		if !validatePackedUint64Padding(packed, rows, pd.BitWidth) {
			return ErrCorrupt
		}
		return nil

	case PartDict:
		if pd.Param != 0 {
			return ErrCorrupt
		}
		if !isLast && len(nextLit) == 0 {
			return ErrCorrupt
		}
		if len(stream) < 2 {
			return ErrCorrupt
		}
		dc := int(binary.LittleEndian.Uint16(stream[:2]))
		if dc == 0 || dc > MaxDictEntries {
			return ErrCorrupt
		}
		wantBW := uint8(bits.Len(uint(dc - 1)))
		if pd.BitWidth != wantBW {
			return ErrCorrupt
		}
		lenTableEnd := 2 + dc*2
		if lenTableEnd > len(stream) {
			return ErrCorrupt
		}
		var dataLen uint64
		for d := range dc {
			dataLen += uint64(binary.LittleEndian.Uint16(stream[2+d*2 : 4+d*2]))
		}
		if dataLen > MaxDictBytes || uint64(lenTableEnd)+dataLen > uint64(len(stream)) {
			return ErrCorrupt
		}
		dataEnd := lenTableEnd + int(dataLen)
		codes := stream[dataEnd:]
		if !bp128.ValidatePadding(codes, rows, pd.BitWidth) {
			return ErrCorrupt
		}
		// Verify dictionary entries are strictly sorted and satisfy canonical split.
		cur := lenTableEnd
		var prev []byte
		for d := range dc {
			el := int(binary.LittleEndian.Uint16(stream[2+d*2 : 4+d*2]))
			entry := stream[cur : cur+el]
			cur += el
			if d > 0 && bytes.Compare(prev, entry) >= 0 {
				return ErrCorrupt
			}
			if !isLast && containsBoundaryCollision(entry, nextLit) {
				return ErrCorrupt
			}
			prev = entry
		}
		// Verify all packed codes are < dc.
		if pd.BitWidth > 0 {
			var chunk [128]uint32
			for off := 0; off < rows; off += len(chunk) {
				n := min(len(chunk), rows-off)
				bp128.UnpackSlice(codes, chunk[:n], off, n, pd.BitWidth)
				for i := range n {
					if chunk[i] >= uint32(dc) {
						return ErrCorrupt
					}
				}
			}
		}
		pd.dictCount = uint16(dc)
		pd.dictLenOff = 2
		pd.dictDataOff = uint32(lenTableEnd)
		pd.dictDataLen = uint32(dataLen)
		pd.dictCodeOff = uint32(dataEnd)
		return nil

	case PartHex:
		if pd.Param == 0 || pd.BitWidth != 0 {
			return ErrCorrupt
		}
		totalNibbles := uint64(rows) * uint64(pd.Param)
		wantBytes := (totalNibbles + 1) >> 1
		if uint64(len(stream)) != wantBytes {
			return ErrCorrupt
		}
		// If total nibble count is odd, the low nibble of the last byte MUST be 0.
		if totalNibbles&1 != 0 && stream[len(stream)-1]&0x0F != 0 {
			return ErrCorrupt
		}
		return nil

	case PartRaw:
		if pd.BitWidth != 0 {
			return ErrCorrupt
		}
		if pd.Param > 0 {
			// Fixed-length raw slot: zero offset table, unambiguous even when nextLit is empty.
			wantBytes := uint64(rows) * uint64(pd.Param)
			if uint64(len(stream)) != wantBytes {
				return ErrCorrupt
			}
			return nil
		}
		// Variable-length raw slot: (rows+1) uint32 offsets + payload.
		if !isLast && len(nextLit) == 0 {
			return ErrCorrupt
		}
		offBytes := uint64(rows+1) * 4
		if uint64(len(stream)) < offBytes {
			return ErrCorrupt
		}
		dataStart := int(offBytes)
		dataLen := uint32(len(stream) - dataStart)
		prevOff := binary.LittleEndian.Uint32(stream[0:4])
		if prevOff != 0 {
			return ErrCorrupt
		}
		for r := range rows {
			nextOff := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+2)*4])
			if nextOff < prevOff || nextOff > dataLen {
				return ErrCorrupt
			}
			if !isLast && containsBoundaryCollision(stream[dataStart+int(prevOff):dataStart+int(nextOff)], nextLit) {
				return ErrCorrupt
			}
			prevOff = nextOff
		}
		if prevOff != dataLen {
			return ErrCorrupt
		}
		pd.rawDataOff = uint32(dataStart)
		return nil

	default:
		return ErrCorrupt
	}
}
