package columnbatch

import (
	"encoding/binary"
	"math/bits"
)

// DictLikeView exposes borrowed dictionary/RLE/const entry access over an
// already-verified stripe column without decoding row payloads. Its bytes
// borrow the immutable stripe and its offsets borrow CompressedOpScratch.
// Finish all access before releasing the stripe or using that scratch again.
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
func (v *DictLikeView) BytesAt(d uint32) []byte {
	b := v.dv.bytesAt(int(d))
	return b[:len(b):len(b)]
}

// Int64At returns the int64 value for TypeInt64/TypeDecimal dictionary code d.
func (v *DictLikeView) Int64At(d uint32) int64 { return v.dv.int64At(int(d)) }

// OpenDictLikeView binds a validated EncDict, EncRLE, or EncConst column from
// an already-verified stripe into dst without re-running CRC32C.
func (vs *VerifiedStripe) OpenDictLikeView(colIdx int, dst *DictLikeView, sc *CompressedOpScratch) (bool, error) {
	if dst != nil {
		*dst = DictLikeView{}
	}
	if dst == nil {
		return false, ErrBoundsExceeded
	}
	if err := vs.checkColVerified(colIdx); err != nil {
		return false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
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
	if dst != nil {
		dst.DictLikeView = DictLikeView{}
		dst.Touched = dst.Touched[:0]
	}
	if dst == nil {
		return false, ErrBoundsExceeded
	}
	if err := vs.checkColVerified(colIdx); err != nil {
		return false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
	ok, err := ci.accumulateDictCodeFreq(sel, hasSel, dst, sc)
	if err != nil {
		dst.DictLikeView = DictLikeView{}
		dst.Touched = dst.Touched[:0]
	}
	return ok, err
}

func (ci *stripeColInfo) accumulateDictCodeFreq(sel []uint32, hasSel bool, dst *DictFreqView, sc *CompressedOpScratch) (bool, error) {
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
	if err := vs.checkColVerified(colIdx); err != nil {
		return 0, false, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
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
	if err := vs.checkColVerified(joinCol); err != nil {
		return dstRows, dstWeights, 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(joinCol)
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
	if err := vs.checkColVerified(colIdx); err != nil {
		return view, dstCodes[:0], dstNulls[:0], false, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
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
	if err := vs.checkColVerified(colIdx); err != nil {
		return dstVals[:0], dstNulls[:0], false, 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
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
		if fv, fok := ci.rawFOR(); fok {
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
	if err := vs.checkColVerified(colIdx); err != nil {
		return dstVals[:0], dstNulls[:0], false, 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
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

// ExtractFactSemiAntiRowsInto scans joinCol (EncConst, EncRLE, EncDict, or
// allNull) over sel (or all rows when !hasSel):
//   - semi (!anti): skips NULLs and emits rows with codePresent[code] != 0.
//   - anti (anti):  emits NULLs OR rows with codePresent[code] == 0.
//
// Zero heap allocations warm.
func (vs *VerifiedStripe) ExtractFactSemiAntiRowsInto(
	joinCol int,
	sel []uint32,
	hasSel bool,
	codePresent []uint8,
	anti bool,
	dstRows []uint32,
	sc *CompressedOpScratch,
) (rows []uint32, dictEntriesChecked uint64, ok bool, err error) {
	dstRows = dstRows[:0]
	if err := vs.checkColVerified(joinCol); err != nil {
		return dstRows, 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(joinCol)
	if ci.rows == 0 || (hasSel && len(sel) == 0) {
		return dstRows, 0, true, nil
	}
	if ci.allNull {
		if !anti {
			return dstRows, 0, true, nil
		}
		if hasSel {
			for _, prU32 := range sel {
				if int(prU32) >= ci.rows {
					return dstRows[:0], 0, false, ErrBoundsExceeded
				}
				dstRows = append(dstRows, prU32)
			}
		} else {
			for pr := range ci.rows {
				dstRows = append(dstRows, uint32(pr))
			}
		}
		return dstRows, 0, true, nil
	}
	dv, offs, okD, err := ci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = offs
	if err != nil || !okD {
		return dstRows, 0, false, err
	}
	dc := dv.dictCount
	if len(codePresent) < dc {
		return dstRows, 0, false, ErrInvalidBatch
	}
	dictEntriesChecked = uint64(dc)
	switch dv.enc {
	case EncConst:
		present := codePresent[0] != 0
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return dstRows[:0], dictEntriesChecked, false, ErrBoundsExceeded
				}
				isNull := ci.isNull(pr)
				if anti {
					if isNull || !present {
						dstRows = append(dstRows, prU32)
					}
				} else if !isNull && present {
					dstRows = append(dstRows, prU32)
				}
			}
		} else {
			for pr := range ci.rows {
				isNull := ci.isNull(pr)
				if anti {
					if isNull || !present {
						dstRows = append(dstRows, uint32(pr))
					}
				} else if !isNull && present {
					dstRows = append(dstRows, uint32(pr))
				}
			}
		}
		return dstRows, dictEntriesChecked, true, nil

	case EncRLE:
		row, off, si := 0, 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dstRows[:0], dictEntriesChecked, false, ErrCorruptStream
			}
			runEnd := row + runLen
			present := codePresent[code] != 0
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					prU32 := sel[si]
					si++
					isNull := ci.isNull(int(prU32))
					if anti {
						if isNull || !present {
							dstRows = append(dstRows, prU32)
						}
					} else if !isNull && present {
						dstRows = append(dstRows, prU32)
					}
				}
			} else if anti {
				if !present {
					for pr := row; pr < runEnd; pr++ {
						dstRows = append(dstRows, uint32(pr))
					}
				} else if ci.hasNulls {
					for pr := row; pr < runEnd; pr++ {
						if ci.isNull(pr) {
							dstRows = append(dstRows, uint32(pr))
						}
					}
				}
			} else if present {
				for pr := row; pr < runEnd; pr++ {
					if !ci.isNull(pr) {
						dstRows = append(dstRows, uint32(pr))
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dstRows[:0], dictEntriesChecked, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return dstRows[:0], dictEntriesChecked, false, ErrBoundsExceeded
		}
		return dstRows, dictEntriesChecked, true, nil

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
					return dstRows[:0], dictEntriesChecked, false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					if anti {
						dstRows = append(dstRows, prU32)
					}
					continue
				}
				var code uint32
				if unpackDirect {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				} else {
					code = codes[pr]
				}
				if code >= uint32(dc) {
					return dstRows[:0], dictEntriesChecked, false, ErrCorruptStream
				}
				present := codePresent[code] != 0
				if (anti && !present) || (!anti && present) {
					dstRows = append(dstRows, prU32)
				}
			}
			return dstRows, dictEntriesChecked, true, nil
		}
		if bw == 8 {
			for pr := range ci.rows {
				if ci.isNull(pr) {
					if anti {
						dstRows = append(dstRows, uint32(pr))
					}
					continue
				}
				code := uint32(packed[pr])
				if code >= uint32(dc) {
					return dstRows[:0], dictEntriesChecked, false, ErrCorruptStream
				}
				present := codePresent[code] != 0
				if (anti && !present) || (!anti && present) {
					dstRows = append(dstRows, uint32(pr))
				}
			}
			return dstRows, dictEntriesChecked, true, nil
		}
		codes := sc.ensureU32b(ci.rows)
		unpackUint32(codes, packed, bw)
		for pr := range ci.rows {
			if ci.isNull(pr) {
				if anti {
					dstRows = append(dstRows, uint32(pr))
				}
				continue
			}
			code := codes[pr]
			if code >= uint32(dc) {
				return dstRows[:0], dictEntriesChecked, false, ErrCorruptStream
			}
			present := codePresent[code] != 0
			if (anti && !present) || (!anti && present) {
				dstRows = append(dstRows, uint32(pr))
			}
		}
		return dstRows, dictEntriesChecked, true, nil
	}
}

func (sc *CompressedOpScratch) nextGrpGen(n int) (seen []uint32, gen uint32) {
	sc.grpGen++
	if sc.grpGen == 0 {
		clear(sc.grpSeen)
		sc.grpGen = 1
	}
	if cap(sc.grpSeen) < n {
		sc.grpSeen = make([]uint32, n)
	} else {
		sc.grpSeen = sc.grpSeen[:n]
	}
	return sc.grpSeen, sc.grpGen
}

// CollectTouchedDictCodes returns each unique non-null local dictionary code
// referenced by the strictly ascending physical row indices in sel on an
// EncConst, EncRLE, or EncDict column. Time complexity is O(len(sel)) (or
// O(runs) scan on EncRLE) with zero heap allocations warm.
func (vs *VerifiedStripe) CollectTouchedDictCodes(
	colIdx int,
	sel []uint32,
	dstTouched []uint32,
	sc *CompressedOpScratch,
) (touched []uint32, ok bool, err error) {
	dstTouched = dstTouched[:0]
	if err := vs.checkColVerified(colIdx); err != nil {
		return dstTouched, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
	if ci.rows == 0 || ci.allNull || len(sel) == 0 {
		return dstTouched, true, nil
	}
	dv, offs, okD, err := ci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = offs
	if err != nil || !okD {
		return dstTouched, false, err
	}
	dc := dv.dictCount
	if dc == 0 {
		return dstTouched, true, nil
	}
	switch dv.enc {
	case EncConst:
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= ci.rows {
				return dstTouched[:0], false, ErrBoundsExceeded
			}
			if !ci.isNull(pr) {
				dstTouched = append(dstTouched, 0)
				return dstTouched, true, nil
			}
		}
		return dstTouched, true, nil

	case EncRLE:
		seen, gen := sc.nextGrpGen(dc)
		row, off, si := 0, 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dstTouched[:0], false, ErrCorruptStream
			}
			runEnd := row + runLen
			added := seen[code] == gen
			for si < len(sel) && int(sel[si]) < runEnd {
				pr := int(sel[si])
				si++
				if !added && !ci.isNull(pr) {
					seen[code] = gen
					dstTouched = append(dstTouched, code)
					added = true
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dstTouched[:0], false, ErrCorruptStream
		}
		if si < len(sel) {
			return dstTouched[:0], false, ErrBoundsExceeded
		}
		return dstTouched, true, nil

	default: // EncDict
		seen, gen := sc.nextGrpGen(dc)
		bw, packed := dv.dictPacked()
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= ci.rows {
				return dstTouched[:0], false, ErrBoundsExceeded
			}
			if ci.isNull(pr) {
				continue
			}
			var code uint32
			if bw == 8 {
				code = uint32(packed[pr])
			} else {
				code = uint32(unpackBitWidthAt(packed, pr, bw))
			}
			if code >= uint32(dc) {
				return dstTouched[:0], false, ErrCorruptStream
			}
			if seen[code] != gen {
				seen[code] = gen
				dstTouched = append(dstTouched, code)
			}
		}
		return dstTouched, true, nil
	}
}

// FusedWeightedGroupSlot holds weighted aggregates accumulated directly into a
// local dictionary-code slot without materializing join pairs or row buffers.
type FusedWeightedGroupSlot struct {
	RowCount uint64
	ValCount uint64
	Sum      int64
	Min      int64
	Max      int64
	HasVal   bool
}

// dictCodeCursor supports monotonic random/sequential access over EncConst,
// EncRLE, or EncDict columns with zero heap allocations.
type dictCodeCursor struct {
	ci        stripeColInfo
	dv        dictLikeView
	bw        int
	packed    []byte
	rleRun    int
	rleRowEnd int
	rleCode   uint32
	rleOff    int
	allNull   bool
}

func (c *dictCodeCursor) init(ci *stripeColInfo, dv dictLikeView) bool {
	c.ci = *ci
	c.dv = dv
	c.allNull = ci.allNull
	if c.allNull {
		return true
	}
	switch dv.enc {
	case EncConst:
		return true
	case EncRLE:
		c.rleRun = 0
		c.rleRowEnd = 0
		c.rleOff = 0
		return true
	case EncDict:
		c.bw, c.packed = dv.dictPacked()
		return true
	default:
		return false
	}
}

func (c *dictCodeCursor) codeAt(pr int) (code uint32, isNull bool, err error) {
	if c.allNull || c.ci.isNull(pr) {
		return 0, true, nil
	}
	switch c.dv.enc {
	case EncConst:
		return 0, false, nil
	case EncRLE:
		for pr >= c.rleRowEnd {
			if c.rleRun >= c.dv.rleRuns {
				return 0, false, ErrCorruptStream
			}
			runLen := int(binary.LittleEndian.Uint16(c.dv.rleData[c.rleOff : c.rleOff+2]))
			rc := uint32(binary.LittleEndian.Uint16(c.dv.rleData[c.rleOff+2 : c.rleOff+4]))
			c.rleOff += 4
			c.rleRun++
			if runLen == 0 || c.rleRowEnd+runLen > c.ci.rows || rc >= uint32(c.dv.dictCount) {
				return 0, false, ErrCorruptStream
			}
			c.rleRowEnd += runLen
			c.rleCode = rc
		}
		return c.rleCode, false, nil
	default: // EncDict
		if c.bw == 8 {
			code = uint32(c.packed[pr])
		} else {
			code = uint32(unpackBitWidthAt(c.packed, pr, c.bw))
		}
		if code >= uint32(c.dv.dictCount) {
			return 0, false, ErrCorruptStream
		}
		return code, false, nil
	}
}

// int64ValCursor supports monotonic random/sequential access over EncConst,
// EncRLE, EncDict, or EncDeltaFOR (mode 0 FOR) TypeInt64/TypeDecimal columns.
type int64ValCursor struct {
	ci        stripeColInfo
	constVal  int64
	rleRuns   int
	rleRun    int
	rleRowEnd int
	rleVal    int64
	rleOff    int
	dv        dictInt64View
	fv        RawFORView
	isZZDelta bool
	zzBW      int
	zzBase    int64
	zzPacked  []byte
	zzRow     int
	zzVal     uint64
	allNull   bool
	unpacked  uint64
	lastRun   int
	constSeen bool
}

func (c *int64ValCursor) init(vs *VerifiedStripe, colIdx int) (ok bool, err error) {
	ci := vs.column(colIdx)
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return false, nil
	}
	c.ci = ci
	c.lastRun = -1
	if ci.allNull {
		c.allNull = true
		return true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return false, ErrCorruptStream
		}
		c.constVal = int64(binary.LittleEndian.Uint64(ci.data))
		return true, nil
	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return false, ErrCorruptStream
		}
		c.rleRuns = runs
		c.rleRun = 0
		c.rleRowEnd = 0
		c.rleOff = 4
		return true, nil
	case EncDict:
		dv, derr := parseDictInt64Meta(ci.data, ci.rows)
		if derr != nil {
			return false, derr
		}
		c.dv = dv
		return true, nil
	case EncDeltaFOR:
		fv, fok := ci.rawFOR()
		if !fok {
			if len(ci.data) >= 10 && ci.data[0] == 2 {
				bw := int(ci.data[1])
				if bw > 64 {
					return false, ErrCorruptStream
				}
				packed := ci.data[10:]
				if len(packed) != packedByteLen(ci.rows-1, bw) {
					return false, ErrCorruptStream
				}
				c.isZZDelta = true
				c.zzBW = bw
				c.zzBase = int64(binary.LittleEndian.Uint64(ci.data[2:10]))
				c.zzPacked = packed
				c.zzRow = 0
				c.zzVal = uint64(c.zzBase)
				return true, nil
			}
			return false, nil
		}
		c.fv = fv
		return true, nil
	default:
		return false, nil
	}
}

func (c *int64ValCursor) valAt(pr int) (val int64, isNull bool, err error) {
	if c.allNull || c.ci.isNull(pr) {
		return 0, true, nil
	}
	switch c.ci.enc {
	case EncConst:
		if !c.constSeen {
			c.constSeen = true
			c.unpacked++
		}
		return c.constVal, false, nil
	case EncRLE:
		for pr >= c.rleRowEnd {
			if c.rleRun >= c.rleRuns {
				return 0, false, ErrCorruptStream
			}
			runLen := int(binary.LittleEndian.Uint16(c.ci.data[c.rleOff : c.rleOff+2]))
			rv := int64(binary.LittleEndian.Uint64(c.ci.data[c.rleOff+2 : c.rleOff+10]))
			c.rleOff += 10
			c.rleRun++
			if runLen == 0 || c.rleRowEnd+runLen > c.ci.rows {
				return 0, false, ErrCorruptStream
			}
			c.rleRowEnd += runLen
			c.rleVal = rv
		}
		if c.rleRun != c.lastRun {
			c.lastRun = c.rleRun
			c.unpacked++
		}
		return c.rleVal, false, nil
	case EncDict:
		code := int(unpackBitWidthAt(c.dv.packed, pr, c.dv.bw))
		if uint(code) >= uint(c.dv.dictCount) {
			return 0, false, ErrCorruptStream
		}
		c.unpacked++
		return c.dv.valueAt(code), false, nil
	default: // EncDeltaFOR mode 0 FOR or mode 2 ZigZag-Delta
		if c.isZZDelta {
			if pr < c.zzRow {
				c.zzRow = 0
				c.zzVal = uint64(c.zzBase)
			}
			for c.zzRow < pr {
				c.zzVal += uint64(zigzagDecode64(unpackBitWidthAt(c.zzPacked, c.zzRow, c.zzBW)))
				c.zzRow++
				c.unpacked++
			}
			if pr == 0 {
				c.unpacked++
			}
			return int64(c.zzVal), false, nil
		}
		c.unpacked++
		return c.fv.Base + int64(unpackBitWidthAt(c.fv.Packed, pr, int(c.fv.BitWidth))), false, nil
	}
}

// FusedWeightedJoinGroupAggInt64 fuses join-key translation, optional group-key
// lookup, optional int64/decimal measure read, and weighted accumulation into a
// single cache-resident pass with zero intermediate matched-row, weight, group-code,
// or measure arrays and zero heap allocations warm.
//
// Pass groupCol < 0 for ungrouped aggregation (accumulates into slot 0).
// Pass valCol < 0 for COUNT(*) only.
func (vs *VerifiedStripe) FusedWeightedJoinGroupAggInt64(
	joinCol int,
	groupCol int,
	valCol int,
	sel []uint32,
	hasSel bool,
	codeFreq []uint64,
	wantSum bool,
	wantMinMax bool,
	wantValCount bool,
	dstSlots []FusedWeightedGroupSlot,
	dstTouched []uint32,
	sc *CompressedOpScratch,
) (
	slots []FusedWeightedGroupSlot,
	touched []uint32,
	gView DictLikeView,
	hasNullGroup bool,
	nullSlot uint32,
	numericUnpacked uint64,
	overflow bool,
	ok bool,
	err error,
) {
	touched = dstTouched[:0]
	if err := vs.checkColVerified(joinCol); err != nil {
		return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
	}
	if groupCol >= 0 {
		if err := vs.checkColVerified(groupCol); err != nil {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
		}
	}
	if valCol >= 0 {
		if err := vs.checkColVerified(valCol); err != nil {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
		}
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	jci := vs.column(joinCol)
	if jci.rows == 0 || jci.allNull || (hasSel && len(sel) == 0) {
		return dstSlots[:0], touched, gView, false, 0, 0, false, true, nil
	}
	jdv, jOffs, jOK, jerr := jci.parseDictLikeMeta(sc.dictOffsB)
	sc.dictOffsB = jOffs
	if jerr != nil || !jOK {
		return dstSlots[:0], touched, gView, false, 0, 0, false, false, jerr
	}
	jdc := jdv.dictCount
	if len(codeFreq) < jdc {
		return dstSlots[:0], touched, gView, false, 0, 0, false, false, ErrInvalidBatch
	}

	var gCur dictCodeCursor
	numSlots := 1
	grouped := groupCol >= 0
	if grouped {
		gci := vs.column(groupCol)
		if gci.allNull {
			gView = DictLikeView{ColType: gci.colType, Scale: gci.scale, Rows: gci.rows}
			hasNullGroup = true
			nullSlot = 0
			numSlots = 1
			gCur.init(&gci, dictLikeView{})
		} else {
			gdv, gOffs, gOK, gerr := gci.parseDictLikeMeta(sc.dictOffs)
			sc.dictOffs = gOffs
			if gerr != nil || !gOK {
				return dstSlots[:0], touched, gView, false, 0, 0, false, false, gerr
			}
			gView = DictLikeView{dv: gdv, ColType: gci.colType, Scale: gci.scale, Rows: gci.rows}
			numSlots = gdv.dictCount
			if numSlots == 0 {
				return dstSlots[:0], touched, gView, false, 0, 0, false, true, nil
			}
			nullSlot = uint32(numSlots)
			if gci.hasNulls {
				hasNullGroup = true
				numSlots++
			}
			if !gCur.init(&gci, gdv) {
				return dstSlots[:0], touched, gView, false, 0, 0, false, false, nil
			}
		}
	}

	var vCur int64ValCursor
	hasValCol := valCol >= 0 && (wantSum || wantMinMax || wantValCount)
	if hasValCol {
		vOK, verr := vCur.init(vs, valCol)
		if verr != nil || !vOK {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, verr
		}
	}

	slots = growScratch(dstSlots, numSlots)
	seen, gen := sc.nextGrpGen(numSlots)

	// Fast dense cache-resident fused path: no closure, no per-row switches,
	// no intermediate mRows/mWeights/gCodes/mVals outputs.
	if !hasSel && jdv.enc == EncDict && !jci.hasNulls &&
		grouped && gCur.dv.enc == EncDict && !gCur.allNull && !gCur.ci.hasNulls &&
		hasValCol && vCur.ci.enc == EncDeltaFOR && !vCur.allNull && !vCur.ci.hasNulls {
		jbw, jPacked := jdv.dictPacked()
		gbw, gPacked := gCur.dv.dictPacked()
		n := jci.rows
		var jCodes, gCodes []uint32
		if jbw != 8 {
			jCodes = sc.ensureU32b(n)
			unpackUint32(jCodes, jPacked, jbw)
		}
		if gbw != 8 {
			gCodes = sc.ensureU32(n)
			unpackUint32(gCodes, gPacked, gbw)
		}
		vals := sc.ensureI64(n)
		UnpackFORInt64(vals, vCur.fv.Packed, vCur.fv.Base, int(vCur.fv.BitWidth))
		for pr := range n {
			var jc uint32
			if jbw == 8 {
				jc = uint32(jPacked[pr])
			} else {
				jc = jCodes[pr]
			}
			if jc >= uint32(jdc) {
				return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
			}
			wt := codeFreq[jc]
			if wt == 0 {
				continue
			}
			var slot uint32
			if gbw == 8 {
				slot = uint32(gPacked[pr])
			} else {
				slot = gCodes[pr]
			}
			if slot >= uint32(gCur.dv.dictCount) {
				return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
			}
			if seen[slot] != gen {
				seen[slot] = gen
				touched = append(touched, slot)
				slots[slot] = FusedWeightedGroupSlot{}
			}
			st := &slots[slot]
			rc, carry := bits.Add64(st.RowCount, wt, 0)
			if carry != 0 || rc > 1<<63-1 {
				return slots, touched, gView, hasNullGroup, nullSlot, uint64(n), true, true, nil
			}
			st.RowCount = rc
			val := vals[pr]
			if wantValCount {
				st.ValCount = rc
			}
			if wantMinMax {
				if !st.HasVal {
					st.Min, st.Max, st.HasVal = val, val, true
				} else {
					if val < st.Min {
						st.Min = val
					}
					if val > st.Max {
						st.Max = val
					}
				}
			}
			if wantSum {
				nextSum, okSum := checkedMulAddInt64(st.Sum, val, wt)
				if !okSum {
					return slots, touched, gView, hasNullGroup, nullSlot, uint64(n), true, true, nil
				}
				st.Sum = nextSum
			}
		}
		return slots, touched, gView, hasNullGroup, nullSlot, uint64(n), false, true, nil
	}

	visit := func(pr int, wt uint64) error {
		if wt == 0 {
			return nil
		}
		var slot uint32
		if grouped {
			gc, gNull, gerr := gCur.codeAt(pr)
			if gerr != nil {
				return gerr
			}
			if gNull {
				slot = nullSlot
			} else {
				slot = gc
			}
		}
		if seen[slot] != gen {
			seen[slot] = gen
			touched = append(touched, slot)
			slots[slot] = FusedWeightedGroupSlot{}
		}
		st := &slots[slot]
		rc, carry := bits.Add64(st.RowCount, wt, 0)
		if carry != 0 || rc > 1<<63-1 {
			overflow = true
			return nil
		}
		st.RowCount = rc
		if !hasValCol {
			return nil
		}
		val, vNull, verr := vCur.valAt(pr)
		if verr != nil {
			return verr
		}
		if vNull {
			return nil
		}
		if wantValCount {
			vc, vcCarry := bits.Add64(st.ValCount, wt, 0)
			if vcCarry != 0 || vc > 1<<63-1 {
				overflow = true
				return nil
			}
			st.ValCount = vc
		}
		if wantMinMax {
			if !st.HasVal {
				st.Min, st.Max, st.HasVal = val, val, true
			} else {
				if val < st.Min {
					st.Min = val
				}
				if val > st.Max {
					st.Max = val
				}
			}
		}
		if wantSum {
			nextSum, okSum := checkedMulAddInt64(st.Sum, val, wt)
			if !okSum {
				overflow = true
				return nil
			}
			st.Sum = nextSum
		}
		return nil
	}

	switch jdv.enc {
	case EncConst:
		wt := codeFreq[0]
		if wt == 0 {
			return slots, touched, gView, hasNullGroup, nullSlot, 0, false, true, nil
		}
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= jci.rows {
					return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrBoundsExceeded
				}
				if !jci.isNull(pr) {
					if verr := visit(pr, wt); verr != nil {
						return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
					}
					if overflow {
						return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
					}
				}
			}
		} else {
			for pr := range jci.rows {
				if !jci.isNull(pr) {
					if verr := visit(pr, wt); verr != nil {
						return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
					}
					if overflow {
						return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
					}
				}
			}
		}

	case EncRLE:
		row, off, si := 0, 0, 0
		for range jdv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(jdv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(jdv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > jci.rows || code >= uint32(jdc) {
				return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
			}
			runEnd := row + runLen
			wt := codeFreq[code]
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					pr := int(sel[si])
					si++
					if wt != 0 && !jci.isNull(pr) {
						if verr := visit(pr, wt); verr != nil {
							return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
						}
						if overflow {
							return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
						}
					}
				}
			} else if wt != 0 {
				for pr := row; pr < runEnd; pr++ {
					if !jci.isNull(pr) {
						if verr := visit(pr, wt); verr != nil {
							return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
						}
						if overflow {
							return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
						}
					}
				}
			}
			row = runEnd
		}
		if row != jci.rows {
			return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrBoundsExceeded
		}

	default: // EncDict
		bw, packed := jdv.dictPacked()
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= jci.rows {
					return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrBoundsExceeded
				}
				if jci.isNull(pr) {
					continue
				}
				var code uint32
				if bw == 8 {
					code = uint32(packed[pr])
				} else {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				}
				if code >= uint32(jdc) {
					return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
				}
				if wt := codeFreq[code]; wt != 0 {
					if verr := visit(pr, wt); verr != nil {
						return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
					}
					if overflow {
						return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
					}
				}
			}
		} else if bw == 8 {
			for pr := range jci.rows {
				if jci.isNull(pr) {
					continue
				}
				code := uint32(packed[pr])
				if code >= uint32(jdc) {
					return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
				}
				if wt := codeFreq[code]; wt != 0 {
					if verr := visit(pr, wt); verr != nil {
						return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
					}
					if overflow {
						return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
					}
				}
			}
		} else {
			for pr := range jci.rows {
				if jci.isNull(pr) {
					continue
				}
				code := uint32(unpackBitWidthAt(packed, pr, bw))
				if code >= uint32(jdc) {
					return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrCorruptStream
				}
				if wt := codeFreq[code]; wt != 0 {
					if verr := visit(pr, wt); verr != nil {
						return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
					}
					if overflow {
						return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, true, true, nil
					}
				}
			}
		}
	}

	return slots, touched, gView, hasNullGroup, nullSlot, vCur.unpacked, false, true, nil
}
