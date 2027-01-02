package columnbatch

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// FusedEncodedDictGroupAggInt64 fuses single-column dictionary/RLE/const
// group-key lookup with optional int64/decimal measure aggregation (COUNT(*),
// COUNT(col), SUM, AVG via Sum+ValCount, MIN, MAX) in one pass with zero
// intermediate row, group-code, or measure arrays and zero heap allocations warm.
//
// Pass valCol < 0 for COUNT(*)-only aggregation.
// Returns (..., ok=false, err=nil) when groupCol or valCol encodings are
// unsupported. Returns (..., overflow=true, ok=true, err=nil) when any checked
// count or 128-bit/int64 sum overflows.
func (vs *VerifiedStripe) FusedEncodedDictGroupAggInt64(
	groupCol int,
	valCol int,
	sel []uint32,
	hasSel bool,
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
	if err := vs.checkColVerified(groupCol); err != nil {
		return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
	}
	if valCol >= 0 {
		if err := vs.checkColVerified(valCol); err != nil {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
		}
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	gci := vs.column(groupCol)
	if gci.rows == 0 || (hasSel && len(sel) == 0) {
		return dstSlots[:0], touched, gView, false, 0, 0, false, true, nil
	}

	var gCur dictCodeCursor
	var gdv dictLikeView
	numSlots := 0
	if gci.allNull {
		gView = DictLikeView{ColType: gci.colType, Scale: gci.scale, Rows: gci.rows}
		hasNullGroup = true
		nullSlot = 0
		numSlots = 1
		gCur.init(&gci, dictLikeView{})
	} else {
		var gOffs []uint32
		var gOK bool
		gdv, gOffs, gOK, err = gci.parseDictLikeMeta(sc.dictOffs)
		sc.dictOffs = gOffs
		if err != nil || !gOK {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, err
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

	hasValCol := valCol >= 0 && (wantSum || wantMinMax || wantValCount)
	var vci stripeColInfo
	if hasValCol {
		vci = vs.column(valCol)
		if vci.colType != TypeInt64 && vci.colType != TypeDecimal {
			return dstSlots[:0], touched, gView, false, 0, 0, false, false, nil
		}
	}

	slots = growScratch(dstSlots, numSlots)
	seen, gen := sc.nextGrpGen(numSlots)

	// Fast path 1: O(runs) run-intersection for (Const|RLE) group x (none|Const|RLE) int64 val.
	if !hasSel && !gci.allNull && !gci.hasNulls &&
		(gdv.enc == EncConst || gdv.enc == EncRLE) &&
		(!hasValCol || (!vci.allNull && (vci.enc == EncConst || vci.enc == EncRLE))) {
		slots, touched, numericUnpacked, overflow, ok, err = fusedGroupRunIntersect(
			&gci, gdv, &vci, hasValCol, wantSum, wantMinMax, wantValCount,
			slots, touched, seen, gen,
		)
		return slots, touched, gView, hasNullGroup, nullSlot, numericUnpacked, overflow, ok, err
	}

	// Fast path 2: dense cache-resident loop for EncDict group x EncDeltaFOR (mode 0) int64 val.
	if !hasSel && !gci.allNull && !gci.hasNulls && gdv.enc == EncDict &&
		hasValCol && !vci.allNull && !vci.hasNulls && vci.enc == EncDeltaFOR {
		if fv, fok := vs.RawFORCol(valCol); fok {
			slots, touched, numericUnpacked, overflow, err = fusedGroupDenseDictFOR(
				&gci, gdv, fv, wantSum, wantMinMax, wantValCount,
				slots, touched, seen, gen, sc,
			)
			return slots, touched, gView, hasNullGroup, nullSlot, numericUnpacked, overflow, err == nil, err
		}
	}

	// General single-pass path covering EncConst/EncRLE/EncDict/allNull groups and
	// EncConst/EncRLE/EncDict/EncDeltaFOR/EncDoD/EncRaw/allNull int64/decimal values.
	var vRead fusedInt64Reader
	if hasValCol {
		var vok bool
		vok, err = vRead.init(vs, valCol)
		if err != nil || !vok {
			return slots[:0], touched[:0], gView, false, 0, 0, false, false, err
		}
	}

	count := gci.rows
	if hasSel {
		count = len(sel)
	}
	for i := range count {
		pr := i
		if hasSel {
			pr = int(sel[i])
			if pr >= gci.rows {
				return slots[:0], touched[:0], gView, false, 0, 0, false, false, ErrBoundsExceeded
			}
		}
		gc, gNull, gerr := gCur.codeAt(pr)
		if gerr != nil {
			return slots[:0], touched[:0], gView, false, 0, 0, false, false, gerr
		}
		slot := gc
		if gNull {
			slot = nullSlot
		}
		if seen[slot] != gen {
			seen[slot] = gen
			touched = append(touched, slot)
			slots[slot] = FusedWeightedGroupSlot{}
		}
		st := &slots[slot]
		rc, carry := bits.Add64(st.RowCount, 1, 0)
		if carry != 0 || rc > 1<<63-1 {
			return slots, touched, gView, hasNullGroup, nullSlot, vRead.unpacked, true, true, nil
		}
		st.RowCount = rc
		if !hasValCol {
			continue
		}
		val, vNull, verr := vRead.valAt(pr)
		if verr != nil {
			return slots[:0], touched[:0], gView, false, 0, 0, false, false, verr
		}
		if vNull {
			continue
		}
		if wantValCount {
			vc, vcCarry := bits.Add64(st.ValCount, 1, 0)
			if vcCarry != 0 || vc > 1<<63-1 {
				return slots, touched, gView, hasNullGroup, nullSlot, vRead.unpacked, true, true, nil
			}
			st.ValCount = vc
		}
		if wantMinMax {
			if !st.HasVal {
				st.Min, st.Max, st.HasVal = val, val, true
			} else if val < st.Min {
				st.Min = val
			} else if val > st.Max {
				st.Max = val
			}
		}
		if wantSum {
			nextSum, okSum := checkedAddInt64(st.Sum, val)
			if !okSum {
				return slots, touched, gView, hasNullGroup, nullSlot, vRead.unpacked, true, true, nil
			}
			st.Sum = nextSum
		}
	}
	return slots, touched, gView, hasNullGroup, nullSlot, vRead.unpacked, false, true, nil
}

func fusedGroupRunIntersect(
	gci *stripeColInfo,
	gdv dictLikeView,
	vci *stripeColInfo,
	hasValCol, wantSum, wantMinMax, wantValCount bool,
	slots []FusedWeightedGroupSlot,
	touched []uint32,
	seen []uint32,
	gen uint32,
) ([]FusedWeightedGroupSlot, []uint32, uint64, bool, bool, error) {
	n := gci.rows
	gRun, gRuns, gOff, gRem := 0, 1, 0, n
	gCode := uint32(0)
	if gdv.enc == EncRLE {
		gRuns = gdv.rleRuns
		gRem = 0
	}

	vRun, vRuns, vOff, vRem := 0, 0, 0, n
	vVal := int64(0)
	var unpacked uint64
	if hasValCol {
		switch vci.enc {
		case EncConst:
			if len(vci.data) != 8 {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
			vVal = int64(binary.LittleEndian.Uint64(vci.data))
			vRuns = 1
			unpacked = 1
		case EncRLE:
			vRuns = numericRunCount(vci.data, n)
			if vRuns == 0 {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
			vOff = 4
			vRem = 0
			unpacked = uint64(vRuns)
		}
	}

	pos := 0
	for pos < n {
		if gRem == 0 {
			if gRun >= gRuns {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
			gRem = int(binary.LittleEndian.Uint16(gdv.rleData[gOff : gOff+2]))
			gCode = uint32(binary.LittleEndian.Uint16(gdv.rleData[gOff+2 : gOff+4]))
			gOff += 4
			gRun++
			if gRem == 0 || pos+gRem > n || gCode >= uint32(gdv.dictCount) {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
		}
		if hasValCol && vRem == 0 {
			if vRun >= vRuns {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
			vRem = int(binary.LittleEndian.Uint16(vci.data[vOff : vOff+2]))
			vVal = int64(binary.LittleEndian.Uint64(vci.data[vOff+2 : vOff+10]))
			vOff += 10
			vRun++
			if vRem == 0 || pos+vRem > n {
				return slots[:0], touched[:0], 0, false, false, ErrCorruptStream
			}
		}
		overlap := gRem
		if vRem < overlap {
			overlap = vRem
		}
		if seen[gCode] != gen {
			seen[gCode] = gen
			touched = append(touched, gCode)
			slots[gCode] = FusedWeightedGroupSlot{}
		}
		st := &slots[gCode]
		rc, carry := bits.Add64(st.RowCount, uint64(overlap), 0)
		if carry != 0 || rc > 1<<63-1 {
			return slots, touched, unpacked, true, true, nil
		}
		st.RowCount = rc
		if hasValCol {
			vCnt := uint64(overlap)
			if vci.hasNulls {
				vCnt = vci.nonNullInRange(pos, pos+overlap)
			}
			if vCnt > 0 {
				if wantValCount {
					vc, vcCarry := bits.Add64(st.ValCount, vCnt, 0)
					if vcCarry != 0 || vc > 1<<63-1 {
						return slots, touched, unpacked, true, true, nil
					}
					st.ValCount = vc
				}
				if wantMinMax {
					if !st.HasVal {
						st.Min, st.Max, st.HasVal = vVal, vVal, true
					} else if vVal < st.Min {
						st.Min = vVal
					} else if vVal > st.Max {
						st.Max = vVal
					}
				}
				if wantSum {
					nextSum, okSum := checkedMulAddInt64(st.Sum, vVal, vCnt)
					if !okSum {
						return slots, touched, unpacked, true, true, nil
					}
					st.Sum = nextSum
				}
			}
		}
		gRem -= overlap
		vRem -= overlap
		pos += overlap
	}
	return slots, touched, unpacked, false, true, nil
}

func absInt64Clamp(v int64) uint64 {
	if v < 0 {
		return uint64(-v)
	}
	return uint64(v)
}

func fusedGroupDenseDictFOR(
	gci *stripeColInfo,
	gdv dictLikeView,
	fv RawFORView,
	wantSum, wantMinMax, wantValCount bool,
	slots []FusedWeightedGroupSlot,
	touched []uint32,
	seen []uint32,
	gen uint32,
	sc *CompressedOpScratch,
) ([]FusedWeightedGroupSlot, []uint32, uint64, bool, error) {
	n := gci.rows
	gbw, gPacked := gdv.dictPacked()
	var gCodes []uint32
	if gbw != 8 {
		gCodes = sc.ensureU32(n)
		unpackUint32(gCodes, gPacked, gbw)
	}
	vals := sc.ensureI64(n)
	UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
	dc := uint32(gdv.dictCount)

	// Prove whether sum over all n rows cannot overflow int64.
	sumSafe := !wantSum
	if wantSum && fv.BitWidth < 40 && n > 0 {
		hiOff := (uint64(1) << uint(fv.BitWidth)) - 1
		hiVal := fv.Base + int64(hiOff)
		if fv.Base <= 0 || hiVal >= fv.Base {
			maxAbs := max(absInt64Clamp(fv.Base), absInt64Clamp(hiVal))
			if maxAbs <= uint64(math.MaxInt64)/uint64(n) {
				sumSafe = true
			}
		}
	}

	denseSlots := dc <= 256 && n >= int(dc)*4
	if denseSlots {
		clear(slots[:dc])
	}
	isBW8 := gbw == 8

	for pr := range n {
		var slot uint32
		if isBW8 {
			slot = uint32(gPacked[pr])
		} else {
			slot = gCodes[pr]
		}
		if slot >= dc {
			return slots[:0], touched[:0], 0, false, ErrCorruptStream
		}
		if !denseSlots && seen[slot] != gen {
			seen[slot] = gen
			touched = append(touched, slot)
			slots[slot] = FusedWeightedGroupSlot{}
		}
		st := &slots[slot]
		rc := st.RowCount + 1
		st.RowCount = rc
		val := vals[pr]
		if wantValCount {
			st.ValCount = rc
		}
		if wantMinMax {
			if rc == 1 {
				st.Min, st.Max, st.HasVal = val, val, true
			} else if val < st.Min {
				st.Min = val
			} else if val > st.Max {
				st.Max = val
			}
		}
		if wantSum {
			if sumSafe {
				st.Sum += val
			} else {
				nextSum, okSum := checkedAddInt64(st.Sum, val)
				if !okSum {
					if denseSlots {
						for c := range dc {
							if slots[c].RowCount > 0 {
								touched = append(touched, c)
							}
						}
					}
					return slots, touched, uint64(n), true, nil
				}
				st.Sum = nextSum
			}
		}
	}
	if denseSlots {
		for c := range dc {
			if slots[c].RowCount > 0 {
				touched = append(touched, c)
			}
		}
	}
	return slots, touched, uint64(n), false, nil
}

type fusedInt64Reader struct {
	cur      int64ValCursor
	isDoD    bool
	isRaw    bool
	dod      RawDoDView
	dodBlock int
	dodStart int
	dodEnd   int
	dodBuf   [dodMiniBlockRows]int64
	rawData  []byte
	ci       stripeColInfo
	unpacked uint64
}

func (r *fusedInt64Reader) init(vs *VerifiedStripe, colIdx int) (bool, error) {
	ci := vs.column(colIdx)
	r.ci = ci
	r.dodBlock = -1
	if ci.allNull {
		return r.cur.init(vs, colIdx)
	}
	switch ci.enc {
	case EncRaw:
		if len(ci.data) != ci.rows*8 {
			return false, ErrCorruptStream
		}
		r.isRaw = true
		r.rawData = ci.data
		return true, nil
	case EncDoD:
		dv, dok := ci.rawDoD()
		if !dok {
			return false, nil
		}
		r.isDoD = true
		r.dod = dv
		return true, nil
	default:
		return r.cur.init(vs, colIdx)
	}
}

func (r *fusedInt64Reader) valAt(pr int) (int64, bool, error) {
	if r.isRaw {
		if r.ci.isNull(pr) {
			return 0, true, nil
		}
		r.unpacked++
		return int64(binary.LittleEndian.Uint64(r.rawData[pr*8 : pr*8+8])), false, nil
	}
	if r.isDoD {
		if r.ci.isNull(pr) {
			return 0, true, nil
		}
		b := pr >> 6
		if b != r.dodBlock {
			if b < 0 || b >= r.dod.NumBlocks {
				return 0, false, ErrBoundsExceeded
			}
			bRows := min(r.dod.Rows-(b<<6), dodMiniBlockRows)
			if err := r.dod.DecodeBlockInto(b, r.dodBuf[:bRows]); err != nil {
				return 0, false, err
			}
			r.dodBlock = b
			r.dodStart = b << 6
			r.dodEnd = r.dodStart + bRows
			r.unpacked += uint64(bRows)
		}
		return r.dodBuf[pr-r.dodStart], false, nil
	}
	v, isNull, err := r.cur.valAt(pr)
	r.unpacked = r.cur.unpacked
	return v, isNull, err
}
