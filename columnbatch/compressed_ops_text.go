package columnbatch

import (
	"bytes"
	"encoding/binary"
)

// MatchEncodedTextEq matches exact equality on EncDict, EncConst, EncRLE,
// EncFSST, EncTemplate, and EncUUID TypeBytes columns without decompressing non-matching rows.
func MatchEncodedTextEq(
	stripe []byte,
	colIdx int,
	needle []byte,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	ci, err := locateStripeCol(stripe, colIdx)
	if err != nil {
		return dst, false, err
	}
	return ci.matchTextEq(needle, dst, sc)
}

func (ci *stripeColInfo) matchTextEq(needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	if ci.colType != TypeBytes {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull || ci.enc == EncAllNull {
		return dst, true, nil
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	return ci.matchBytesPayloadEq(needle, dst, sc)
}

func (ci *stripeColInfo) matchBytesEqSimple(needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	data, rows := ci.data, ci.rows
	switch ci.enc {
	case EncConst:
		val, err := parseConstBytes(data, false)
		if err != nil {
			return dst, false, err
		}
		if bytes.Equal(val, needle) {
			return ci.emitNonNullRange(0, rows, dst), true, nil
		}
		return dst, true, nil

	case EncRLE:
		dc, lens, arena, offs, runs, rData, err := parseRLEBytesMeta(data, rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dst, false, err
		}
		target := -1
		for d := 0; d < dc; d++ {
			if bytes.Equal(rleBytesEntryAt(lens, arena, offs, d), needle) {
				target = d
				break
			}
		}
		if target < 0 {
			return dst, true, nil
		}
		tU := uint32(target)
		row := 0
		off := 0
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(rData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(rData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > rows || code >= uint32(dc) {
				return dst, false, ErrCorruptStream
			}
			if code == tU {
				dst = ci.emitNonNullRange(row, row+runLen, dst)
			}
			row += runLen
		}
		if row != rows {
			return dst, false, ErrCorruptStream
		}
		return dst, true, nil

	case EncDict:
		v, offs, err := parseDictBytesMeta(data, rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dst, false, err
		}
		idx := v.lowerBound(needle)
		if idx >= v.dictCount || !bytes.Equal(v.entryAt(idx), needle) {
			return dst, true, nil
		}
		target := uint32(idx)
		if swarDst, handled, err := ci.swarFilterPacked(v.packed, rows, v.bw, target, target, uint32(v.dictCount-1), dst); handled {
			return swarDst, true, err
		}
		dst, err = ci.filterPackedCodes(v.packed, v.bw, v.dictCount, target, target, dst, sc)
		return dst, true, err

	default:
		return dst, false, nil
	}
}

func (ci *stripeColInfo) matchBytesPayloadEq(needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	switch ci.enc {
	case EncConst, EncRLE, EncDict:
		return ci.matchBytesEqSimple(needle, dst, sc)

	case EncFSST:
		return ci.matchFSSTEq(needle, dst)
	case EncTemplate:
		return ci.matchTemplateEq(needle, dst, sc)
	case EncUUID:
		return ci.matchUUIDEq(needle, dst)
	default:
		return dst, false, nil
	}
}

func (ci *stripeColInfo) matchTemplateEq(needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	data, rows := ci.data, ci.rows
	v, err := parseTemplateMeta(data, rows, ci.nonNullInRange(0, rows))
	if err != nil {
		return dst, false, err
	}

	// Reject incompatible static fragments before unpacking any columns.
	var possible [tplMaxTemplates]bool
	var slotVals [tplMaxTemplates][tplMaxSlots][]byte
	candidates := v.residualRows
	for t := range v.numTemplates {
		td := &v.tpls[t]
		if td.match(needle, slotVals[t][:td.numSlots]) {
			possible[t] = true
			candidates += td.rows
		}
	}
	if candidates == 0 {
		return dst, true, nil
	}

	// Partition a single buffer by template ID, including the residual ID.
	sc.tplMatches = growScratch(sc.tplMatches, candidates)
	buf := sc.tplMatches
	for i := range buf {
		buf[i] = true
	}
	var hits [tplMaxTemplates + 1][]bool
	for t := range v.numTemplates {
		if !possible[t] {
			continue
		}
		td := &v.tpls[t]
		hits[t], buf = buf[:td.rows], buf[td.rows:]
		for s := range td.numSlots {
			if err := sc.intersectTemplateSlot(hits[t], td.slots[s], slotVals[t][s]); err != nil {
				return dst, false, err
			}
		}
	}
	if v.residualRows > 0 {
		hits[v.numTemplates] = buf
		res := tplSlotMeta{colType: TypeBytes, enc: v.resEnc, data: v.resData}
		if err := sc.intersectTemplateSlot(buf, res, needle); err != nil {
			return dst, false, err
		}
	}

	// Nested dictionary filters also unpack into sc.u32. Read the template
	// IDs only after the filters finish, then consume hits in row order.
	ids := sc.ensureU32(rows)
	unpackUint32(ids, v.idsPacked, v.idBW)
	for row, id := range ids {
		if ci.isNull(row) {
			continue
		}
		if id > uint32(v.numTemplates) {
			return dst, false, ErrCorruptStream
		}
		if id < uint32(v.numTemplates) && !possible[id] {
			continue
		}
		if len(hits[id]) == 0 {
			return dst, false, ErrCorruptStream
		}
		if hits[id][0] {
			dst = append(dst, uint32(row))
		}
		hits[id] = hits[id][1:]
	}
	return dst, true, nil
}

func (sc *CompressedOpScratch) intersectTemplateSlot(matches []bool, slot tplSlotMeta, want []byte) error {
	rows := len(matches)
	var wantInt int64
	if slot.colType == TypeInt64 {
		var ok bool
		wantInt, ok = isCanonicalNonNegInt64(want)
		if !ok {
			clear(matches)
			return nil
		}
	} else {
		values := stripeColInfo{enc: slot.enc, data: slot.data, rows: rows}
		idxs, ok, err := values.matchBytesPayloadEq(want, sc.u32b[:0], sc)
		sc.u32b = idxs
		if err != nil {
			return err
		}
		if ok {
			// Filters return ordered row indices. Clear the gaps so earlier
			// slot comparisons remain in effect without a second bitmap.
			start := 0
			for _, idx := range idxs {
				clear(matches[start:idx])
				start = int(idx) + 1
			}
			clear(matches[start:])
			return nil
		}
	}

	col := &sc.wideCol
	col.Reset()
	col.Type, col.Rows = slot.colType, rows
	if err := sc.wideBatch.decodeColumn(col, slot.enc, colFlagAllValid, rows, slot.data); err != nil {
		return err
	}
	if slot.colType == TypeInt64 {
		for i, val := range col.I64[:rows] {
			matches[i] = matches[i] && val == wantInt
		}
	} else {
		for i := range matches {
			matches[i] = matches[i] && bytes.Equal(col.Bytes(i), want)
		}
	}
	return nil
}

func inBytesRangeStrict(val, lo, hi []byte, hasLo, hasHi, strictLo, strictHi bool) bool {
	if hasLo {
		c := bytes.Compare(val, lo)
		if c < 0 || (strictLo && c == 0) {
			return false
		}
	}
	if hasHi {
		c := bytes.Compare(val, hi)
		if c > 0 || (strictHi && c == 0) {
			return false
		}
	}
	return true
}

// MinMaxEncodedBytes computes exact lexicographical min and max values for a
// TypeBytes column directly on EncDict (O(1)), EncConst (O(1)), EncRLE (O(dict)),
// EncRaw (O(rows)), EncUUID (O(nonNull) uint64 scan), and EncTemplate (zero-strconv
// power-of-10 digit-width buckets for int64 slot 0). Returns ok=false for encodings
// that require full decompression (e.g. EncFSST, EncLZ4).
func (vs *VerifiedStripe) MinMaxEncodedBytes(
	col int,
	dstMin, dstMax []byte,
	sc *CompressedOpScratch,
) (minOut, maxOut []byte, found bool, ok bool, err error) {
	dstMin = dstMin[:0]
	dstMax = dstMax[:0]
	if err := vs.checkColVerified(col); err != nil {
		return dstMin, dstMax, false, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(col)
	return ci.minMaxBytes(dstMin, dstMax, sc)
}

func (ci *stripeColInfo) minMaxBytes(dstMin, dstMax []byte, sc *CompressedOpScratch) (minOut, maxOut []byte, found bool, ok bool, err error) {
	if ci.colType != TypeBytes {
		return dstMin[:0], dstMax[:0], false, false, nil
	}
	if ci.rows == 0 || ci.allNull || ci.enc == EncAllNull {
		return dstMin[:0], dstMax[:0], false, true, nil
	}
	switch ci.enc {
	case EncConst:
		val, err := parseConstBytes(ci.data, false)
		if err != nil {
			return dstMin[:0], dstMax[:0], false, false, err
		}
		return append(dstMin[:0], val...), append(dstMax[:0], val...), true, true, nil

	case EncDict:
		v, offs, err := parseDictBytesMeta(ci.data, ci.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dstMin[:0], dstMax[:0], false, false, err
		}
		if v.dictCount == 0 {
			return dstMin[:0], dstMax[:0], false, true, nil
		}
		minEntry := v.entryAt(0)
		maxEntry := v.entryAt(v.dictCount - 1)
		return append(dstMin[:0], minEntry...), append(dstMax[:0], maxEntry...), true, true, nil

	case EncRLE:
		dc, lens, arena, offs, runs, rData, err := parseRLEBytesMeta(ci.data, ci.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dstMin[:0], dstMax[:0], false, false, err
		}
		// Validate run framing and mark live codes.
		words := NullWords(dc)
		clear(sc.matchBits[:words])
		row, off := 0, 0
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(rData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(rData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dstMin[:0], dstMax[:0], false, false, ErrCorruptStream
			}
			sc.matchBits[code>>6] |= uint64(1) << (code & 63)
			row += runLen
		}
		if row != ci.rows {
			return dstMin[:0], dstMax[:0], false, false, ErrCorruptStream
		}
		minOut = dstMin[:0]
		maxOut = dstMax[:0]
		for d := 0; d < dc; d++ {
			if (sc.matchBits[d>>6]>>(uint(d)&63))&1 == 0 {
				continue
			}
			e := rleBytesEntryAt(lens, arena, offs, d)
			if !found {
				minOut = append(minOut[:0], e...)
				maxOut = append(maxOut[:0], e...)
				found = true
			} else {
				if bytes.Compare(e, minOut) < 0 {
					minOut = append(minOut[:0], e...)
				}
				if bytes.Compare(e, maxOut) > 0 {
					maxOut = append(maxOut[:0], e...)
				}
			}
		}
		return minOut, maxOut, found, true, nil

	case EncRaw:
		arenaLen, err := parseRawArenaLen(ci.data)
		if err != nil {
			return dstMin[:0], dstMax[:0], false, false, err
		}
		metaBytes := uint64(4) + uint64(ci.rows)*4
		if metaBytes+uint64(arenaLen) != uint64(len(ci.data)) {
			return dstMin[:0], dstMax[:0], false, false, ErrCorruptStream
		}
		rawArena := ci.data[int(metaBytes):]
		minOut = dstMin[:0]
		maxOut = dstMax[:0]
		var arenaOff uint64
		for i := 0; i < ci.rows; i++ {
			lU32 := binary.LittleEndian.Uint32(ci.data[4+i*4 : 8+i*4])
			if lU32 > MaxCellLen || arenaOff+uint64(lU32) > uint64(arenaLen) {
				return dstMin[:0], dstMax[:0], false, false, ErrCorruptStream
			}
			start := int(arenaOff)
			arenaOff += uint64(lU32)
			if ci.isNull(i) {
				continue
			}
			val := rawArena[start : start+int(lU32)]
			if !found {
				minOut = append(minOut[:0], val...)
				maxOut = append(maxOut[:0], val...)
				found = true
			} else {
				if bytes.Compare(val, minOut) < 0 {
					minOut = append(minOut[:0], val...)
				}
				if bytes.Compare(val, maxOut) > 0 {
					maxOut = append(maxOut[:0], val...)
				}
			}
		}
		if arenaOff != uint64(arenaLen) {
			return dstMin[:0], dstMax[:0], false, false, ErrCorruptStream
		}
		return minOut, maxOut, found, true, nil

	case EncUUID:
		minOut, maxOut, found, err = ci.minMaxUUID(dstMin, dstMax)
		return minOut, maxOut, found, err == nil, err

	case EncTemplate:
		minOut, maxOut, found, err = ci.minMaxTemplate(dstMin, dstMax, sc)
		return minOut, maxOut, found, err == nil, err

	default:
		return dstMin[:0], dstMax[:0], false, false, nil
	}
}

// FilterEncodedBytesRangeStrict evaluates a strict or inclusive lexicographical
// range predicate on a TypeBytes column of a VerifiedStripe:
//   - lo < val  (if strictLo) or lo <= val (if !strictLo) when hasLo
//   - val < hi  (if strictHi) or val <= hi (if !strictHi) when hasHi
//
// Supports EncConst, EncDict, EncRLE, EncRaw, EncUUID, and EncTemplate directly.
func FilterEncodedBytesRangeStrict(
	vs *VerifiedStripe,
	col int,
	lo, hi []byte,
	hasLo, hasHi, strictLo, strictHi bool,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if err := vs.checkColVerified(col); err != nil {
		return dst, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(col)
	return ci.filterBytesRangeStrict(lo, hi, hasLo, hasHi, strictLo, strictHi, dst, sc)
}

func (ci *stripeColInfo) filterBytesRangeStrict(
	lo, hi []byte,
	hasLo, hasHi, strictLo, strictHi bool,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	if ci.colType != TypeBytes {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull || ci.enc == EncAllNull {
		return dst, true, nil
	}
	if hasLo && hasHi {
		cmp := bytes.Compare(lo, hi)
		if cmp > 0 || (cmp == 0 && (strictLo || strictHi)) {
			return dst, true, nil
		}
	}
	if !hasLo && !hasHi {
		return ci.emitAllNonNull(dst), true, nil
	}
	switch ci.enc {
	case EncConst:
		val, err := parseConstBytes(ci.data, false)
		if err != nil {
			return dst, false, err
		}
		if inBytesRangeStrict(val, lo, hi, hasLo, hasHi, strictLo, strictHi) {
			return ci.emitAllNonNull(dst), true, nil
		}
		return dst, true, nil

	case EncRLE:
		dc, lens, arena, offs, runs, rData, err := parseRLEBytesMeta(ci.data, ci.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dst, false, err
		}
		words := NullWords(dc)
		clear(sc.matchBits[:words])
		matchCount := 0
		for d := 0; d < dc; d++ {
			e := rleBytesEntryAt(lens, arena, offs, d)
			if inBytesRangeStrict(e, lo, hi, hasLo, hasHi, strictLo, strictHi) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchCount++
			}
		}
		if matchCount == 0 {
			return dst, true, nil
		}
		if matchCount == dc {
			return ci.emitAllNonNull(dst), true, nil
		}
		row, off := 0, 0
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(rData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(rData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dst, false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(code&63))&1 != 0 {
				dst = ci.emitNonNullRange(row, row+runLen, dst)
			}
			row += runLen
		}
		if row != ci.rows {
			return dst, false, ErrCorruptStream
		}
		return dst, true, nil

	case EncDict:
		v, offs, err := parseDictBytesMeta(ci.data, ci.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dst, false, err
		}
		codeLo := 0
		if hasLo {
			if strictLo {
				codeLo = v.upperBound(lo)
			} else {
				codeLo = v.lowerBound(lo)
			}
		}
		codeHi := v.dictCount - 1
		if hasHi {
			if strictHi {
				codeHi = v.lowerBound(hi) - 1
			} else {
				codeHi = v.upperBound(hi) - 1
			}
		}
		if codeLo > codeHi {
			return dst, true, nil
		}
		if codeLo == 0 && codeHi == v.dictCount-1 {
			return ci.emitAllNonNull(dst), true, nil
		}
		loU := uint32(codeLo)
		hiU := uint32(codeHi)
		if swarDst, handled, err := ci.swarFilterPacked(v.packed, ci.rows, v.bw, loU, hiU, uint32(v.dictCount-1), dst); handled {
			return swarDst, true, err
		}
		dst, err = ci.filterPackedCodes(v.packed, v.bw, v.dictCount, loU, hiU, dst, sc)
		return dst, true, err

	case EncRaw:
		arenaLen, err := parseRawArenaLen(ci.data)
		if err != nil {
			return dst, false, err
		}
		metaBytes := uint64(4) + uint64(ci.rows)*4
		if metaBytes+uint64(arenaLen) != uint64(len(ci.data)) {
			return dst, false, ErrCorruptStream
		}
		rawArena := ci.data[int(metaBytes):]
		var arenaOff uint64
		for i := 0; i < ci.rows; i++ {
			lU32 := binary.LittleEndian.Uint32(ci.data[4+i*4 : 8+i*4])
			if lU32 > MaxCellLen || arenaOff+uint64(lU32) > uint64(arenaLen) {
				return dst, false, ErrCorruptStream
			}
			start := int(arenaOff)
			arenaOff += uint64(lU32)
			if ci.isNull(i) {
				continue
			}
			if inBytesRangeStrict(rawArena[start:start+int(lU32)], lo, hi, hasLo, hasHi, strictLo, strictHi) {
				dst = append(dst, uint32(i))
			}
		}
		if arenaOff != uint64(arenaLen) {
			return dst, false, ErrCorruptStream
		}
		return dst, true, nil

	case EncUUID:
		return ci.filterUUIDRangeStrict(lo, hi, hasLo, hasHi, strictLo, strictHi, dst)

	case EncTemplate:
		return ci.filterTemplateRangeStrict(lo, hi, hasLo, hasHi, strictLo, strictHi, dst, sc)

	default:
		return dst, false, nil
	}
}
