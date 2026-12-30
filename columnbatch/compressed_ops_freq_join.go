package columnbatch

import (
	"encoding/binary"
	"math/bits"
)

// DictLikeView exposes borrowed dictionary/RLE/const entry access over an
// already-verified stripe column without decoding row payloads.
type DictLikeView struct {
	dv      dictLikeView
	ColType ColType
	Scale   int8
	Rows    int
}

// DictCount returns the number of dictionary entries (1 for EncConst).
func (v *DictLikeView) DictCount() int { return v.dv.dictCount }

// Encoding returns the physical encoding (EncDict, EncRLE, or EncConst).
func (v *DictLikeView) Encoding() Encoding { return v.dv.enc }

// HashAt returns the canonical 64-bit hash for dictionary code d.
func (v *DictLikeView) HashAt(d uint32) uint64 { return v.dv.hashAt(int(d)) }

// BytesAt returns the borrowed byte slice for TypeBytes dictionary code d.
func (v *DictLikeView) BytesAt(d uint32) []byte { return v.dv.bytesAt(int(d)) }

// Int64At returns the int64 value for TypeInt64/TypeDecimal dictionary code d.
func (v *DictLikeView) Int64At(d uint32) int64 { return v.dv.int64At(int(d)) }

// OpenDictLikeView binds a validated EncDict, EncRLE, or EncConst column from
// an already-verified stripe into dst without re-running CRC32C.
func (vs *VerifiedStripe) OpenDictLikeView(colIdx int, dst *DictLikeView, sc *CompressedOpScratch) (bool, error) {
	if dst == nil || colIdx < 0 || colIdx >= len(vs.cols) {
		return false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.rows == 0 || ci.allNull {
		*dst = DictLikeView{ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}
		return true, nil
	}
	dv, offs, ok, err := ci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = offs
	if err != nil || !ok {
		return false, err
	}
	*dst = DictLikeView{
		dv:      dv,
		ColType: ci.colType,
		Scale:   ci.scale,
		Rows:    ci.rows,
	}
	return true, nil
}

// DictFreqView holds per-local-code selected non-null row frequencies for one
// stripe column. Only codes listed in Touched have Counts[code] > 0.
type DictFreqView struct {
	DictLikeView
	Counts  []uint64
	Touched []uint32
}

func (f *DictFreqView) addCount(code uint32, n uint64) {
	if n == 0 {
		return
	}
	if f.Counts[code] == 0 {
		f.Touched = append(f.Touched, code)
	}
	f.Counts[code] += n
}

// AccumulateDictCodeFreq counts selected non-null rows per local dictionary
// code directly over an already-verified stripe column (EncConst, EncRLE, or
// EncDict) without decoding dictionary strings or materializing row pairs.
//
// When hasSel is true, sel must be strictly ascending physical row indices.
// Touched contains only dictionary codes with at least one selected non-null row.
func (vs *VerifiedStripe) AccumulateDictCodeFreq(
	colIdx int,
	sel []uint32,
	hasSel bool,
	dst *DictFreqView,
	sc *CompressedOpScratch,
) (bool, error) {
	if dst == nil || colIdx < 0 || colIdx >= len(vs.cols) {
		return false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	dst.Touched = dst.Touched[:0]
	if ci.rows == 0 || ci.allNull || (hasSel && len(sel) == 0) {
		dst.DictLikeView = DictLikeView{ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}
		return true, nil
	}
	dv, offs, ok, err := ci.parseDictLikeMeta(sc.dictOffs)
	sc.dictOffs = offs
	if err != nil || !ok {
		return false, err
	}
	dst.DictLikeView = DictLikeView{
		dv:      dv,
		ColType: ci.colType,
		Scale:   ci.scale,
		Rows:    ci.rows,
	}
	dc := dv.dictCount
	dst.Counts = growScratch(dst.Counts, dc)
	clear(dst.Counts)

	switch dv.enc {
	case EncConst:
		if hasSel {
			var cnt uint64
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					cnt++
				}
			}
			dst.addCount(0, cnt)
		} else {
			dst.addCount(0, ci.nonNullInRange(0, ci.rows))
		}
		return true, nil

	case EncRLE:
		row := 0
		off := 0
		si := 0
		for r := 0; r < dv.rleRuns; r++ {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return false, ErrCorruptStream
			}
			runEnd := row + runLen
			if hasSel {
				var cnt uint64
				for si < len(sel) && int(sel[si]) < runEnd {
					pr := int(sel[si])
					if !ci.isNull(pr) {
						cnt++
					}
					si++
				}
				dst.addCount(code, cnt)
				if si >= len(sel) {
					// Continue validating remaining runs? No full scan needed only if
					// header could be corrupt; validate run bounds cheaply.
					row = runEnd
					continue
				}
			} else {
				dst.addCount(code, ci.nonNullInRange(row, runEnd))
			}
			row = runEnd
		}
		if row != ci.rows {
			return false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return false, ErrBoundsExceeded
		}
		return true, nil

	default: // EncDict
		bw, packed := dv.dictPacked()
		if hasSel {
			unpackDirect := len(sel)*4 <= ci.rows
			var codes []uint32
			if !unpackDirect {
				codes = sc.ensureU32(ci.rows)
				unpackUint32(codes, packed, bw)
			}
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					continue
				}
				var code uint32
				if unpackDirect {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				} else {
					code = codes[pr]
				}
				if code >= uint32(dc) {
					return false, ErrCorruptStream
				}
				dst.addCount(code, 1)
			}
			return true, nil
		}
		if bw == 8 {
			if !ci.hasNulls {
				for pr := range ci.rows {
					code := uint32(packed[pr])
					if code >= uint32(dc) {
						return false, ErrCorruptStream
					}
					dst.addCount(code, 1)
				}
				return true, nil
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
					code := uint32(packed[pos+bit])
					if code >= uint32(dc) {
						return false, ErrCorruptStream
					}
					dst.addCount(code, 1)
					valid &= valid - 1
				}
				pos += take
			}
			return true, nil
		}
		codes := sc.ensureU32(ci.rows)
		unpackUint32(codes, packed, bw)
		if !ci.hasNulls {
			for pr := range ci.rows {
				code := codes[pr]
				if code >= uint32(dc) {
					return false, ErrCorruptStream
				}
				dst.addCount(code, 1)
			}
			return true, nil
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
				code := codes[pos+bit]
				if code >= uint32(dc) {
					return false, ErrCorruptStream
				}
				dst.addCount(code, 1)
				valid &= valid - 1
			}
			pos += take
		}
		return true, nil
	}
}

func addFreqChecked(total, a, b uint64) (uint64, bool) {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return 0, true
	}
	sum, carry := bits.Add64(total, lo, 0)
	if carry != 0 {
		return 0, true
	}
	return sum, false
}

// SumTranslatedDictFreq computes sum(codeFreq[code(r)]) over all selected
// non-null rows r of an EncConst, EncRLE, or EncDict column inside an
// already-verified stripe, with zero pair materialization and checked uint64
// arithmetic.
func (vs *VerifiedStripe) SumTranslatedDictFreq(
	colIdx int,
	sel []uint32,
	hasSel bool,
	codeFreq []uint64,
	sc *CompressedOpScratch,
) (total uint64, overflow, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return 0, false, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.rows == 0 || ci.allNull || (hasSel && len(sel) == 0) {
		return 0, false, true, nil
	}
	dv, offs, okD, err := ci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = offs
	if err != nil || !okD {
		return 0, false, false, err
	}
	dc := dv.dictCount
	if len(codeFreq) < dc {
		return 0, false, false, ErrInvalidBatch
	}

	switch dv.enc {
	case EncConst:
		freq := codeFreq[0]
		if freq == 0 {
			return 0, false, true, nil
		}
		var cnt uint64
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return 0, false, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					cnt++
				}
			}
		} else {
			cnt = ci.nonNullInRange(0, ci.rows)
		}
		total, overflow = addFreqChecked(0, freq, cnt)
		return total, overflow, true, nil

	case EncRLE:
		row := 0
		off := 0
		si := 0
		for r := 0; r < dv.rleRuns; r++ {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return 0, false, false, ErrCorruptStream
			}
			runEnd := row + runLen
			freq := codeFreq[code]
			if hasSel {
				var cnt uint64
				for si < len(sel) && int(sel[si]) < runEnd {
					if freq != 0 && !ci.isNull(int(sel[si])) {
						cnt++
					}
					si++
				}
				if freq != 0 && cnt != 0 {
					total, overflow = addFreqChecked(total, freq, cnt)
					if overflow {
						return 0, true, true, nil
					}
				}
			} else if freq != 0 {
				cnt := ci.nonNullInRange(row, runEnd)
				if cnt != 0 {
					total, overflow = addFreqChecked(total, freq, cnt)
					if overflow {
						return 0, true, true, nil
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return 0, false, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return 0, false, false, ErrBoundsExceeded
		}
		return total, false, true, nil

	default: // EncDict
		bw, packed := dv.dictPacked()
		if hasSel {
			unpackDirect := len(sel)*4 <= ci.rows
			var codes []uint32
			if !unpackDirect {
				codes = sc.ensureU32b(ci.rows)
				unpackUint32(codes, packed, bw)
			}
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return 0, false, false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					continue
				}
				var code uint32
				if unpackDirect {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				} else {
					code = codes[pr]
				}
				if code >= uint32(dc) {
					return 0, false, false, ErrCorruptStream
				}
				sum, carry := bits.Add64(total, codeFreq[code], 0)
				if carry != 0 {
					return 0, true, true, nil
				}
				total = sum
			}
			return total, false, true, nil
		}
		if bw == 8 {
			if !ci.hasNulls {
				for pr := range ci.rows {
					code := uint32(packed[pr])
					if code >= uint32(dc) {
						return 0, false, false, ErrCorruptStream
					}
					sum, carry := bits.Add64(total, codeFreq[code], 0)
					if carry != 0 {
						return 0, true, true, nil
					}
					total = sum
				}
				return total, false, true, nil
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
					code := uint32(packed[pos+bit])
					if code >= uint32(dc) {
						return 0, false, false, ErrCorruptStream
					}
					sum, carry := bits.Add64(total, codeFreq[code], 0)
					if carry != 0 {
						return 0, true, true, nil
					}
					total = sum
					valid &= valid - 1
				}
				pos += take
			}
			return total, false, true, nil
		}
		codes := sc.ensureU32b(ci.rows)
		unpackUint32(codes, packed, bw)
		if !ci.hasNulls {
			for pr := range ci.rows {
				code := codes[pr]
				if code >= uint32(dc) {
					return 0, false, false, ErrCorruptStream
				}
				sum, carry := bits.Add64(total, codeFreq[code], 0)
				if carry != 0 {
					return 0, true, true, nil
				}
				total = sum
			}
			return total, false, true, nil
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
				code := codes[pos+bit]
				if code >= uint32(dc) {
					return 0, false, false, ErrCorruptStream
				}
				sum, carry := bits.Add64(total, codeFreq[code], 0)
				if carry != 0 {
					return 0, true, true, nil
				}
				total = sum
				valid &= valid - 1
			}
			pos += take
		}
		return total, false, true, nil
	}
}

// ExtractFactJoinWeightsInto scans joinCol (EncConst, EncRLE, or EncDict) over
// sel (or all rows when !hasSel), skips NULLs and keys with codeFreq[code] == 0,
// and writes surviving (factRow, weight) pairs into dstRows[:0] and dstWeights[:0].
// Output length is strictly bounded by the stripe row count (zero Cartesian blowup)
// and allocates 0 B/op warm.
func (vs *VerifiedStripe) ExtractFactJoinWeightsInto(
	joinCol int,
	sel []uint32,
	hasSel bool,
	codeFreq []uint64,
	dstRows []uint32,
	dstWeights []uint64,
	sc *CompressedOpScratch,
) (rows []uint32, weights []uint64, dictEntriesChecked uint64, ok bool, err error) {
	dstRows = dstRows[:0]
	dstWeights = dstWeights[:0]
	if joinCol < 0 || joinCol >= len(vs.cols) {
		return dstRows, dstWeights, 0, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[joinCol]
	if ci.rows == 0 || ci.allNull || (hasSel && len(sel) == 0) {
		return dstRows, dstWeights, 0, true, nil
	}
	dv, offs, okD, err := ci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = offs
	if err != nil || !okD {
		return dstRows, dstWeights, 0, false, err
	}
	dc := dv.dictCount
	if len(codeFreq) < dc {
		return dstRows, dstWeights, 0, false, ErrInvalidBatch
	}
	dictEntriesChecked = uint64(dc)
	switch dv.enc {
	case EncConst:
		w := codeFreq[0]
		if w == 0 {
			return dstRows, dstWeights, dictEntriesChecked, true, nil
		}
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return dstRows, dstWeights, dictEntriesChecked, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					dstRows = append(dstRows, prU32)
					dstWeights = append(dstWeights, w)
				}
			}
		} else {
			for pr := range ci.rows {
				if !ci.isNull(pr) {
					dstRows = append(dstRows, uint32(pr))
					dstWeights = append(dstWeights, w)
				}
			}
		}
		return dstRows, dstWeights, dictEntriesChecked, true, nil

	case EncRLE:
		row, off, si := 0, 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dstRows, dstWeights, dictEntriesChecked, false, ErrCorruptStream
			}
			runEnd := row + runLen
			w := codeFreq[code]
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					prU32 := sel[si]
					si++
					if w != 0 && !ci.isNull(int(prU32)) {
						dstRows = append(dstRows, prU32)
						dstWeights = append(dstWeights, w)
					}
				}
			} else if w != 0 {
				for pr := row; pr < runEnd; pr++ {
					if !ci.isNull(pr) {
						dstRows = append(dstRows, uint32(pr))
						dstWeights = append(dstWeights, w)
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dstRows, dstWeights, dictEntriesChecked, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return dstRows, dstWeights, dictEntriesChecked, false, ErrBoundsExceeded
		}
		return dstRows, dstWeights, dictEntriesChecked, true, nil

	default: // EncDict
		bw, packed := dv.dictPacked()
		if hasSel {
			unpackDirect := len(sel)*4 <= ci.rows
			var codes []uint32
			if !unpackDirect {
				codes = sc.ensureU32b(ci.rows)
				unpackUint32(codes, packed, bw)
			}
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return dstRows, dstWeights, dictEntriesChecked, false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					continue
				}
				var code uint32
				if unpackDirect {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				} else {
					code = codes[pr]
				}
				if code >= uint32(dc) {
					return dstRows, dstWeights, dictEntriesChecked, false, ErrCorruptStream
				}
				if w := codeFreq[code]; w != 0 {
					dstRows = append(dstRows, prU32)
					dstWeights = append(dstWeights, w)
				}
			}
			return dstRows, dstWeights, dictEntriesChecked, true, nil
		}
		if bw == 8 {
			for pr := range ci.rows {
				if ci.isNull(pr) {
					continue
				}
				code := uint32(packed[pr])
				if code >= uint32(dc) {
					return dstRows, dstWeights, dictEntriesChecked, false, ErrCorruptStream
				}
				if w := codeFreq[code]; w != 0 {
					dstRows = append(dstRows, uint32(pr))
					dstWeights = append(dstWeights, w)
				}
			}
			return dstRows, dstWeights, dictEntriesChecked, true, nil
		}
		codes := sc.ensureU32b(ci.rows)
		unpackUint32(codes, packed, bw)
		for pr := range ci.rows {
			if ci.isNull(pr) {
				continue
			}
			code := codes[pr]
			if code >= uint32(dc) {
				return dstRows, dstWeights, dictEntriesChecked, false, ErrCorruptStream
			}
			if w := codeFreq[code]; w != 0 {
				dstRows = append(dstRows, uint32(pr))
				dstWeights = append(dstWeights, w)
			}
		}
		return dstRows, dstWeights, dictEntriesChecked, true, nil
	}
}

// GatherDictLikeCodesInto gathers local dictionary codes (without expanding
// strings) for the strictly ascending physical row indices in rows.
// dstNulls[i] is 1 when row rows[i] is NULL and 0 otherwise.
func (vs *VerifiedStripe) GatherDictLikeCodesInto(
	colIdx int,
	rows []uint32,
	dstCodes []uint32,
	dstNulls []uint8,
	sc *CompressedOpScratch,
) (view DictLikeView, codes []uint32, nulls []uint8, hasNull, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return view, dstCodes[:0], dstNulls[:0], false, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	n := len(rows)
	codes = growScratch(dstCodes, n)
	nulls = growScratch(dstNulls, n)
	if n == 0 {
		return DictLikeView{ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}, codes, nulls, false, true, nil
	}
	if ci.allNull {
		for i := range n {
			codes[i] = 0
			nulls[i] = 1
		}
		return DictLikeView{ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}, codes, nulls, true, true, nil
	}
	dv, offs, okD, err := ci.parseDictLikeMeta(sc.dictOffs)
	sc.dictOffs = offs
	if err != nil || !okD {
		return view, codes[:0], nulls[:0], false, false, err
	}
	view = DictLikeView{dv: dv, ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}
	dc := dv.dictCount
	switch dv.enc {
	case EncConst:
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return view, codes[:0], nulls[:0], false, false, ErrBoundsExceeded
			}
			codes[i] = 0
			if ci.isNull(pr) {
				nulls[i] = 1
				hasNull = true
			} else {
				nulls[i] = 0
			}
		}
		return view, codes, nulls, hasNull, true, nil

	case EncRLE:
		row, off, si := 0, 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return view, codes[:0], nulls[:0], false, false, ErrCorruptStream
			}
			runEnd := row + runLen
			for si < n && int(rows[si]) < runEnd {
				pr := int(rows[si])
				if ci.isNull(pr) {
					codes[si] = 0
					nulls[si] = 1
					hasNull = true
				} else {
					codes[si] = code
					nulls[si] = 0
				}
				si++
			}
			row = runEnd
		}
		if row != ci.rows {
			return view, codes[:0], nulls[:0], false, false, ErrCorruptStream
		}
		if si < n {
			return view, codes[:0], nulls[:0], false, false, ErrBoundsExceeded
		}
		return view, codes, nulls, hasNull, true, nil

	default: // EncDict
		bw, packed := dv.dictPacked()
		unpackDirect := n*4 <= ci.rows
		var allCodes []uint32
		if !unpackDirect {
			allCodes = sc.ensureU32(ci.rows)
			unpackUint32(allCodes, packed, bw)
		}
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return view, codes[:0], nulls[:0], false, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				codes[i] = 0
				nulls[i] = 1
				hasNull = true
				continue
			}
			var code uint32
			if unpackDirect {
				code = uint32(unpackBitWidthAt(packed, pr, bw))
			} else {
				code = allCodes[pr]
			}
			if code >= uint32(dc) {
				return view, codes[:0], nulls[:0], false, false, ErrCorruptStream
			}
			codes[i] = code
			nulls[i] = 0
		}
		return view, codes, nulls, hasNull, true, nil
	}
}

// GatherEncodedInt64Into gathers int64/decimal values and null flags for the
// strictly ascending physical row indices in rows directly from the encoded
// stripe column without decoding a full Batch.
func (vs *VerifiedStripe) GatherEncodedInt64Into(
	colIdx int,
	rows []uint32,
	dstVals []int64,
	dstNulls []uint8,
	sc *CompressedOpScratch,
) (vals []int64, nulls []uint8, hasNull bool, unpacked uint64, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dstVals[:0], dstNulls[:0], false, 0, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return dstVals[:0], dstNulls[:0], false, 0, false, nil
	}
	n := len(rows)
	vals = growScratch(dstVals, n)
	nulls = growScratch(dstNulls, n)
	if n == 0 {
		return vals, nulls, false, 0, true, nil
	}
	if ci.allNull {
		for i := range n {
			vals[i] = 0
			nulls[i] = 1
		}
		return vals, nulls, true, 0, true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				vals[i] = 0
				nulls[i] = 1
				hasNull = true
			} else {
				vals[i] = v
				nulls[i] = 0
			}
		}
		return vals, nulls, hasNull, 1, true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
		}
		row, off, si := 0, 4, 0
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
			}
			runEnd := row + runLen
			if si < n && int(rows[si]) < runEnd {
				unpacked++
				for si < n && int(rows[si]) < runEnd {
					pr := int(rows[si])
					if ci.isNull(pr) {
						vals[si] = 0
						nulls[si] = 1
						hasNull = true
					} else {
						vals[si] = v
						nulls[si] = 0
					}
					si++
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
		}
		if si < n {
			return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
		}
		return vals, nulls, hasNull, unpacked, true, nil

	case EncDict:
		dv, derr := parseDictInt64Meta(ci.data, ci.rows)
		if derr != nil {
			return vals[:0], nulls[:0], false, 0, false, derr
		}
		unpackDirect := n*4 <= ci.rows
		var allCodes []uint32
		if !unpackDirect {
			allCodes = sc.ensureU32(ci.rows)
			unpackUint32(allCodes, dv.packed, dv.bw)
		}
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				vals[i] = 0
				nulls[i] = 1
				hasNull = true
				continue
			}
			var code int
			if unpackDirect {
				code = int(unpackBitWidthAt(dv.packed, pr, dv.bw))
			} else {
				code = int(allCodes[pr])
			}
			if uint(code) >= uint(dv.dictCount) {
				return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
			}
			vals[i] = dv.valueAt(code)
			nulls[i] = 0
			unpacked++
		}
		return vals, nulls, hasNull, unpacked, true, nil

	case EncDeltaFOR:
		if fv, fok := vs.RawFORCol(colIdx); fok {
			if n*4 <= ci.rows {
				for i, prU32 := range rows {
					pr := int(prU32)
					if pr >= ci.rows {
						return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
					}
					if ci.isNull(pr) {
						vals[i] = 0
						nulls[i] = 1
						hasNull = true
						continue
					}
					vals[i] = fv.Base + int64(unpackBitWidthAt(fv.Packed, pr, int(fv.BitWidth)))
					nulls[i] = 0
					unpacked++
				}
				return vals, nulls, hasNull, unpacked, true, nil
			}
			all := sc.ensureI64(ci.rows)
			UnpackFORInt64(all, fv.Packed, fv.Base, int(fv.BitWidth))
			for i, prU32 := range rows {
				pr := int(prU32)
				if pr >= ci.rows {
					return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					vals[i] = 0
					nulls[i] = 1
					hasNull = true
				} else {
					vals[i] = all[pr]
					nulls[i] = 0
				}
			}
			return vals, nulls, hasNull, uint64(ci.rows), true, nil
		}
		all := sc.ensureI64(ci.rows)
		col := Column{Type: ci.colType, Rows: ci.rows, I64: all}
		if derr := sc.wideBatch.decodeInt64Column(&col, ci.enc, ci.rows, ci.data); derr != nil {
			return vals[:0], nulls[:0], false, 0, false, derr
		}
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				vals[i] = 0
				nulls[i] = 1
				hasNull = true
			} else {
				vals[i] = col.I64[pr]
				nulls[i] = 0
			}
		}
		return vals, nulls, hasNull, uint64(ci.rows), true, nil

	default:
		all := sc.ensureI64(ci.rows)
		col := Column{Type: ci.colType, Rows: ci.rows, I64: all}
		if derr := sc.wideBatch.decodeInt64Column(&col, ci.enc, ci.rows, ci.data); derr != nil {
			return vals[:0], nulls[:0], false, 0, false, derr
		}
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				vals[i] = 0
				nulls[i] = 1
				hasNull = true
			} else {
				vals[i] = col.I64[pr]
				nulls[i] = 0
			}
		}
		return vals, nulls, hasNull, uint64(ci.rows), true, nil
	}
}

// GatherEncodedFloat64Into gathers float64 values and null flags for the
// strictly ascending physical row indices in rows directly from the encoded
// stripe column without decoding a full Batch.
func (vs *VerifiedStripe) GatherEncodedFloat64Into(
	colIdx int,
	rows []uint32,
	dstVals []float64,
	dstNulls []uint8,
	sc *CompressedOpScratch,
) (vals []float64, nulls []uint8, hasNull bool, unpacked uint64, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dstVals[:0], dstNulls[:0], false, 0, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeFloat64 {
		return dstVals[:0], dstNulls[:0], false, 0, false, nil
	}
	n := len(rows)
	vals = growScratch(dstVals, n)
	nulls = growScratch(dstNulls, n)
	if n == 0 {
		return vals, nulls, false, 0, true, nil
	}
	if ci.allNull {
		for i := range n {
			vals[i] = 0
			nulls[i] = 1
		}
		return vals, nulls, true, 0, true, nil
	}
	if ci.enc == EncConst {
		if len(ci.data) != 8 {
			return vals[:0], nulls[:0], false, 0, false, ErrCorruptStream
		}
		bits64 := binary.LittleEndian.Uint64(ci.data)
		var f float64
		// Decode constant float64 without unsafe via math.Float64frombits? Use local helper via decodeFloat64Column.
		var single [1]float64
		col := Column{Type: TypeFloat64, Rows: ci.rows, F64: single[:]}
		_ = bits64
		if ci.rows == 1 {
			if derr := sc.wideBatch.decodeFloat64Column(&col, ci.enc, 1, ci.data); derr != nil {
				return vals[:0], nulls[:0], false, 0, false, derr
			}
			f = col.F64[0]
		} else {
			all := sc.ensureF64(ci.rows)
			col.F64 = all
			if derr := sc.wideBatch.decodeFloat64Column(&col, ci.enc, ci.rows, ci.data); derr != nil {
				return vals[:0], nulls[:0], false, 0, false, derr
			}
			f = col.F64[0]
		}
		for i, prU32 := range rows {
			pr := int(prU32)
			if pr >= ci.rows {
				return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				vals[i] = 0
				nulls[i] = 1
				hasNull = true
			} else {
				vals[i] = f
				nulls[i] = 0
			}
		}
		return vals, nulls, hasNull, 1, true, nil
	}
	all := sc.ensureF64(ci.rows)
	col := Column{Type: TypeFloat64, Rows: ci.rows, F64: all}
	if derr := sc.wideBatch.decodeFloat64Column(&col, ci.enc, ci.rows, ci.data); derr != nil {
		return vals[:0], nulls[:0], false, 0, false, derr
	}
	for i, prU32 := range rows {
		pr := int(prU32)
		if pr >= ci.rows {
			return vals[:0], nulls[:0], false, 0, false, ErrBoundsExceeded
		}
		if ci.isNull(pr) {
			vals[i] = 0
			nulls[i] = 1
			hasNull = true
		} else {
			vals[i] = col.F64[pr]
			nulls[i] = 0
		}
	}
	return vals, nulls, hasNull, uint64(ci.rows), true, nil
}
