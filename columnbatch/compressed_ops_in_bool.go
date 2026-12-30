package columnbatch

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

func appendAllNonNullRows(dst []uint32, ci *stripeColInfo) []uint32 {
	if !ci.hasNulls {
		for r := range ci.rows {
			dst = append(dst, uint32(r))
		}
		return dst
	}
	pos := 0
	for pos < ci.rows {
		w := pos >> 6
		take := min(ci.rows-pos, 64)
		valid := ^binary.LittleEndian.Uint64(ci.nullData[w*8 : w*8+8])
		if take < 64 {
			valid &= (uint64(1) << uint(take)) - 1
		}
		for valid != 0 {
			bit := bits.TrailingZeros64(valid)
			dst = append(dst, uint32(pos+bit))
			valid &= valid - 1
		}
		pos += take
	}
	return dst
}

func appendRangeNonNullRows(dst []uint32, ci *stripeColInfo, start, end int) []uint32 {
	if !ci.hasNulls {
		for r := start; r < end; r++ {
			dst = append(dst, uint32(r))
		}
		return dst
	}
	pos := start
	for pos < end {
		w := pos >> 6
		lo := uint(pos & 63)
		take := min(end-pos, 64-int(lo))
		valid := (^binary.LittleEndian.Uint64(ci.nullData[w*8 : w*8+8])) >> lo
		if take < 64 {
			valid &= (uint64(1) << uint(take)) - 1
		}
		for valid != 0 {
			bit := bits.TrailingZeros64(valid)
			dst = append(dst, uint32(pos+bit))
			valid &= valid - 1
		}
		pos += take
	}
	return dst
}

// FilterBoolEq evaluates (col == want) directly over an encoded TypeBool column
// (EncConst, EncRaw, or EncRLE) inside an already-verified stripe with zero
// heap allocations warm.
func (vs *VerifiedStripe) FilterBoolEq(
	colIdx int,
	want bool,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	_ = sc
	ci := &vs.cols[colIdx]
	if ci.colType != TypeBool {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull {
		return dst, true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 1 || (ci.data[0] != 0 && ci.data[0] != 1) {
			return dst, false, ErrCorruptStream
		}
		if (ci.data[0] == 1) != want {
			return dst, true, nil
		}
		return appendAllNonNullRows(dst, ci), true, nil

	case EncRaw:
		nw := NullWords(ci.rows)
		if len(ci.data) != nw*8 {
			return dst, false, ErrCorruptStream
		}
		for w := range nw {
			word := binary.LittleEndian.Uint64(ci.data[w*8 : w*8+8])
			take := min(ci.rows-w*64, 64)
			var tailMask uint64 = ^uint64(0)
			if take < 64 {
				tailMask = (uint64(1) << uint(take)) - 1
				if word&^tailMask != 0 {
					return dst[:0], false, ErrCorruptStream
				}
			}
			match := word
			if !want {
				match = ^word
			}
			match &= tailMask
			if ci.hasNulls {
				match &^= binary.LittleEndian.Uint64(ci.nullData[w*8 : w*8+8])
			}
			base := w << 6
			for match != 0 {
				bit := bits.TrailingZeros64(match)
				dst = append(dst, uint32(base+bit))
				match &= match - 1
			}
		}
		return dst, true, nil

	case EncRLE:
		if len(ci.data) < 5 || (ci.data[0] != 0 && ci.data[0] != 1) {
			return dst, false, ErrCorruptStream
		}
		runsU32 := binary.LittleEndian.Uint32(ci.data[1:5])
		if runsU32 == 0 || runsU32 > uint32(ci.rows) || len(ci.data) != 5+int(runsU32)*2 {
			return dst, false, ErrCorruptStream
		}
		bit := ci.data[0]
		row, off := 0, 5
		for range int(runsU32) {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			off += 2
			if runLen == 0 || row+runLen > ci.rows {
				return dst[:0], false, ErrCorruptStream
			}
			if (bit == 1) == want {
				dst = appendRangeNonNullRows(dst, ci, row, row+runLen)
			}
			row += runLen
			bit ^= 1
		}
		if row != ci.rows {
			return dst[:0], false, ErrCorruptStream
		}
		return dst, true, nil

	default:
		return dst, false, nil
	}
}

func bytesInList(val []byte, needles [][]byte) bool {
	for _, n := range needles {
		if bytes.Equal(val, n) {
			return true
		}
	}
	return false
}

// FilterDictInBytes evaluates (col IN needles) directly on EncConst, EncRLE, or
// EncDict TypeBytes columns inside an already-verified stripe by checking each
// unique dictionary entry once and scanning packed codes with zero heap
// allocations warm.
func (vs *VerifiedStripe) FilterDictInBytes(
	colIdx int,
	needles [][]byte,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeBytes {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull || len(needles) == 0 {
		return dst, true, nil
	}
	dv, offs, ok, err := ci.parseDictLikeMeta(sc.dictOffs)
	sc.dictOffs = offs
	if err != nil || !ok {
		return dst, false, err
	}
	dc := dv.dictCount
	switch dv.enc {
	case EncConst:
		if !bytesInList(dv.constBytes, needles) {
			return dst, true, nil
		}
		return appendAllNonNullRows(dst, ci), true, nil

	case EncRLE:
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		matchedAny := false
		for d := range dc {
			if bytesInList(dv.bytesAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchedAny = true
			}
		}
		if !matchedAny {
			return dst, true, nil
		}
		row, off := 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := int(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = appendRangeNonNullRows(dst, ci, row, row+runLen)
			}
			row += runLen
		}
		if row != ci.rows {
			return dst[:0], false, ErrCorruptStream
		}
		return dst, true, nil

	default: // EncDict
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		matchedAny := false
		for d := range dc {
			if bytesInList(dv.bytesAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchedAny = true
			}
		}
		if !matchedAny {
			return dst, true, nil
		}
		bw, packed := dv.dictPacked()
		if bw == 8 {
			for r := range ci.rows {
				if ci.isNull(r) {
					continue
				}
				code := int(packed[r])
				if code >= dc {
					return dst[:0], false, ErrCorruptStream
				}
				if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
					dst = append(dst, uint32(r))
				}
			}
			return dst, true, nil
		}
		codes := sc.ensureU32(ci.rows)
		unpackUint32(codes, packed, bw)
		for r, cU32 := range codes {
			if ci.isNull(r) {
				continue
			}
			code := int(cU32)
			if code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil
	}
}

func int64InList(v int64, needles []int64) bool {
	for _, n := range needles {
		if v == n {
			return true
		}
	}
	return false
}

// FilterInt64In evaluates (col IN needles) directly on EncConst, EncRLE,
// EncDict, or EncFOR TypeInt64/TypeDecimal columns inside an already-verified
// stripe with zero heap allocations warm.
func (vs *VerifiedStripe) FilterInt64In(
	colIdx int,
	needles []int64,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull || len(needles) == 0 {
		return dst, true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return dst, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		if !int64InList(v, needles) {
			return dst, true, nil
		}
		return appendAllNonNullRows(dst, ci), true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return dst, false, ErrCorruptStream
		}
		row, off := 0, 4
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return dst[:0], false, ErrCorruptStream
			}
			if int64InList(v, needles) {
				dst = appendRangeNonNullRows(dst, ci, row, row+runLen)
			}
			row += runLen
		}
		if row != ci.rows {
			return dst[:0], false, ErrCorruptStream
		}
		return dst, true, nil

	case EncDict:
		dv, derr := parseDictInt64Meta(ci.data, ci.rows)
		if derr != nil {
			return dst, false, derr
		}
		dc := dv.dictCount
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		matchedAny := false
		for d := range dc {
			if int64InList(dv.valueAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchedAny = true
			}
		}
		if !matchedAny {
			return dst, true, nil
		}
		codes := sc.ensureU32(ci.rows)
		unpackUint32(codes, dv.packed, dv.bw)
		for r, cU32 := range codes {
			if ci.isNull(r) {
				continue
			}
			code := int(cU32)
			if code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil

	case EncDeltaFOR:
		fv, fok := vs.RawFORCol(colIdx)
		if !fok {
			return dst, false, nil
		}
		minN, maxN := needles[0], needles[0]
		for _, n := range needles[1:] {
			if n < minN {
				minN = n
			}
			if n > maxN {
				maxN = n
			}
		}
		// Quick range hull reject against FOR bounds [Base, Base + 2^bw - 1].
		if maxN < fv.Base {
			return dst, true, nil
		}
		if fv.BitWidth < 63 {
			maxOff := uint64(0)
			if fv.BitWidth > 0 {
				maxOff = (uint64(1) << fv.BitWidth) - 1
			}
			if uint64(minN-fv.Base) > maxOff && minN >= fv.Base {
				return dst, true, nil
			}
		}
		vals := sc.ensureI64(ci.rows)
		UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
		for r, v := range vals {
			if ci.isNull(r) || v < minN || v > maxN {
				continue
			}
			if int64InList(v, needles) {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil

	case EncDoD:
		dv, dok := vs.RawDoDCol(colIdx)
		if !dok {
			return dst, false, nil
		}
		minN, maxN := needles[0], needles[0]
		for _, n := range needles[1:] {
			if n < minN {
				minN = n
			}
			if n > maxN {
				maxN = n
			}
		}
		var tmp [dodMiniBlockRows]int64
		for b := range dv.NumBlocks {
			rowStart, blockRows, bMin, bMax, allNull, herr := dv.BlockHeader(b)
			if herr != nil {
				return dst[:0], false, herr
			}
			if allNull || bMax < minN || bMin > maxN {
				continue
			}
			if bMin == bMax {
				if int64InList(bMin, needles) {
					dst = appendRangeNonNullRows(dst, ci, rowStart, rowStart+blockRows)
				}
				continue
			}
			if derr := dv.DecodeBlockInto(b, tmp[:blockRows]); derr != nil {
				return dst[:0], false, derr
			}
			nullWord := dv.BlockNullWord(b)
			for i := range blockRows {
				if (nullWord>>uint(i))&1 != 0 {
					continue
				}
				v := tmp[i]
				if v >= minN && v <= maxN && int64InList(v, needles) {
					dst = append(dst, uint32(rowStart+i))
				}
			}
		}
		return dst, true, nil

	default:
		return dst, false, nil
	}
}

// FilterIsNull evaluates (col IS NULL) across any column type and encoding
// inside an already-verified stripe by scanning only the null bitmap words
// (zero value bytes touched, zero heap allocations warm).
func (vs *VerifiedStripe) FilterIsNull(
	colIdx int,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	_ = sc
	ci := &vs.cols[colIdx]
	if ci.rows == 0 || !ci.hasNulls {
		return dst, true, nil
	}
	if ci.allNull {
		for r := range ci.rows {
			dst = append(dst, uint32(r))
		}
		return dst, true, nil
	}
	nw := NullWords(ci.rows)
	if len(ci.nullData) < nw*8 {
		return dst[:0], false, ErrCorruptStream
	}
	for w := range nw {
		word := binary.LittleEndian.Uint64(ci.nullData[w*8 : w*8+8])
		take := min(ci.rows-w*64, 64)
		if take < 64 {
			word &= (uint64(1) << uint(take)) - 1
		}
		base := w << 6
		for word != 0 {
			bit := bits.TrailingZeros64(word)
			dst = append(dst, uint32(base+bit))
			word &= word - 1
		}
	}
	return dst, true, nil
}

// FilterIsNotNull evaluates (col IS NOT NULL) across any column type and
// encoding inside an already-verified stripe by scanning only the null bitmap
// words (zero value bytes touched, zero heap allocations warm).
func (vs *VerifiedStripe) FilterIsNotNull(
	colIdx int,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	_ = sc
	ci := &vs.cols[colIdx]
	if ci.rows == 0 || ci.allNull {
		return dst, true, nil
	}
	if ci.hasNulls && len(ci.nullData) < NullWords(ci.rows)*8 {
		return dst[:0], false, ErrCorruptStream
	}
	return appendAllNonNullRows(dst, ci), true, nil
}

// FilterDictNotInBytes evaluates (col NOT IN needles) directly on EncConst,
// EncRLE, or EncDict TypeBytes columns inside an already-verified stripe.
// NULL rows are skipped per SQL three-valued logic.
func (vs *VerifiedStripe) FilterDictNotInBytes(
	colIdx int,
	needles [][]byte,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeBytes {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull {
		return dst, true, nil
	}
	if len(needles) == 0 {
		return appendAllNonNullRows(dst, ci), true, nil
	}
	dv, offs, ok, err := ci.parseDictLikeMeta(sc.dictOffs)
	sc.dictOffs = offs
	if err != nil || !ok {
		return dst, false, err
	}
	dc := dv.dictCount
	switch dv.enc {
	case EncConst:
		if bytesInList(dv.constBytes, needles) {
			return dst, true, nil
		}
		return appendAllNonNullRows(dst, ci), true, nil

	case EncRLE:
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		keptAny := false
		for d := range dc {
			if !bytesInList(dv.bytesAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				keptAny = true
			}
		}
		if !keptAny {
			return dst, true, nil
		}
		row, off := 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := int(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = appendRangeNonNullRows(dst, ci, row, row+runLen)
			}
			row += runLen
		}
		if row != ci.rows {
			return dst[:0], false, ErrCorruptStream
		}
		return dst, true, nil

	default: // EncDict
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		keptAny := false
		for d := range dc {
			if !bytesInList(dv.bytesAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				keptAny = true
			}
		}
		if !keptAny {
			return dst, true, nil
		}
		bw, packed := dv.dictPacked()
		if bw == 8 {
			for r := range ci.rows {
				if ci.isNull(r) {
					continue
				}
				code := int(packed[r])
				if code >= dc {
					return dst[:0], false, ErrCorruptStream
				}
				if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
					dst = append(dst, uint32(r))
				}
			}
			return dst, true, nil
		}
		codes := sc.ensureU32(ci.rows)
		unpackUint32(codes, packed, bw)
		for r, cU32 := range codes {
			if ci.isNull(r) {
				continue
			}
			code := int(cU32)
			if code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil
	}
}

// FilterInt64NotIn evaluates (col NOT IN needles) directly on EncConst,
// EncRLE, EncDict, EncDeltaFOR (mode 0 FOR), or EncDoD TypeInt64/TypeDecimal
// columns inside an already-verified stripe. NULL rows are skipped per SQL 3VL.
func (vs *VerifiedStripe) FilterInt64NotIn(
	colIdx int,
	needles []int64,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull {
		return dst, true, nil
	}
	if len(needles) == 0 {
		return appendAllNonNullRows(dst, ci), true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return dst, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		if int64InList(v, needles) {
			return dst, true, nil
		}
		return appendAllNonNullRows(dst, ci), true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return dst, false, ErrCorruptStream
		}
		row, off := 0, 4
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return dst[:0], false, ErrCorruptStream
			}
			if !int64InList(v, needles) {
				dst = appendRangeNonNullRows(dst, ci, row, row+runLen)
			}
			row += runLen
		}
		if row != ci.rows {
			return dst[:0], false, ErrCorruptStream
		}
		return dst, true, nil

	case EncDict:
		dv, derr := parseDictInt64Meta(ci.data, ci.rows)
		if derr != nil {
			return dst, false, derr
		}
		dc := dv.dictCount
		words := (dc + 63) >> 6
		clear(sc.matchBits[:words])
		keptAny := false
		for d := range dc {
			if !int64InList(dv.valueAt(d), needles) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				keptAny = true
			}
		}
		if !keptAny {
			return dst, true, nil
		}
		codes := sc.ensureU32(ci.rows)
		unpackUint32(codes, dv.packed, dv.bw)
		for r, cU32 := range codes {
			if ci.isNull(r) {
				continue
			}
			code := int(cU32)
			if code >= dc {
				return dst[:0], false, ErrCorruptStream
			}
			if (sc.matchBits[code>>6]>>(uint(code)&63))&1 != 0 {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil

	case EncDeltaFOR:
		fv, fok := vs.RawFORCol(colIdx)
		if !fok {
			return dst, false, nil
		}
		minN, maxN := needles[0], needles[0]
		for _, n := range needles[1:] {
			if n < minN {
				minN = n
			}
			if n > maxN {
				maxN = n
			}
		}
		// Quick range hull accept when every FOR value is strictly outside [minN, maxN].
		if maxN < fv.Base {
			return appendAllNonNullRows(dst, ci), true, nil
		}
		if fv.BitWidth < 63 {
			maxOff := uint64(0)
			if fv.BitWidth > 0 {
				maxOff = (uint64(1) << fv.BitWidth) - 1
			}
			if minN >= fv.Base && uint64(minN-fv.Base) > maxOff {
				return appendAllNonNullRows(dst, ci), true, nil
			}
		}
		vals := sc.ensureI64(ci.rows)
		UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
		for r, v := range vals {
			if ci.isNull(r) {
				continue
			}
			if v < minN || v > maxN || !int64InList(v, needles) {
				dst = append(dst, uint32(r))
			}
		}
		return dst, true, nil

	case EncDoD:
		dv, dok := vs.RawDoDCol(colIdx)
		if !dok {
			return dst, false, nil
		}
		minN, maxN := needles[0], needles[0]
		for _, n := range needles[1:] {
			if n < minN {
				minN = n
			}
			if n > maxN {
				maxN = n
			}
		}
		var tmp [dodMiniBlockRows]int64
		for b := range dv.NumBlocks {
			rowStart, blockRows, bMin, bMax, allNull, herr := dv.BlockHeader(b)
			if herr != nil {
				return dst[:0], false, herr
			}
			if allNull {
				continue
			}
			if bMax < minN || bMin > maxN {
				dst = appendRangeNonNullRows(dst, ci, rowStart, rowStart+blockRows)
				continue
			}
			if bMin == bMax {
				if !int64InList(bMin, needles) {
					dst = appendRangeNonNullRows(dst, ci, rowStart, rowStart+blockRows)
				}
				continue
			}
			if derr := dv.DecodeBlockInto(b, tmp[:blockRows]); derr != nil {
				return dst[:0], false, derr
			}
			nullWord := dv.BlockNullWord(b)
			for i := range blockRows {
				if (nullWord>>uint(i))&1 != 0 {
					continue
				}
				v := tmp[i]
				if v < minN || v > maxN || !int64InList(v, needles) {
					dst = append(dst, uint32(rowStart+i))
				}
			}
		}
		return dst, true, nil

	default:
		return dst, false, nil
	}
}
