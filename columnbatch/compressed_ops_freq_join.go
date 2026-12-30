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
