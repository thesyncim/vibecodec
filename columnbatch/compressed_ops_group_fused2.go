package columnbatch

import (
	"math"
	"math/bits"
)

const maxFused2ColGroupSlots = 8192

// FusedEncodedDict2ColGroupAggInt64 fuses two-column dictionary/RLE/const
// group-key lookup with optional int64/decimal measure aggregation (COUNT(*),
// COUNT(col), SUM, AVG via Sum+ValCount, MIN, MAX) in a single pass with zero
// intermediate row, group-code, or measure arrays and zero heap allocations warm.
//
// Each touched composite slot index s decodes to:
//
//	c0 = s / stride1, c1 = s % stride1
//
// where c0 == nullSlot0 (when hasNull0) represents NULL on groupCol0 and
// c1 == nullSlot1 (when hasNull1) represents NULL on groupCol1.
//
// Declines (ok=false, err=nil) when encodings are unsupported or when the
// cross-product slot count exceeds maxFused2ColGroupSlots (8192).
func (vs *VerifiedStripe) FusedEncodedDict2ColGroupAggInt64(
	groupCol0 int,
	groupCol1 int,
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
	gView0 DictLikeView,
	gView1 DictLikeView,
	hasNull0 bool,
	hasNull1 bool,
	nullSlot0 uint32,
	nullSlot1 uint32,
	stride1 uint32,
	numericUnpacked uint64,
	overflow bool,
	ok bool,
	err error,
) {
	touched = dstTouched[:0]
	if err := vs.checkColVerified(groupCol0); err != nil {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
	}
	if err := vs.checkColVerified(groupCol1); err != nil {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
	}
	if valCol >= 0 {
		if err := vs.checkColVerified(valCol); err != nil {
			return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
		}
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	gci0 := vs.column(groupCol0)
	gci1 := vs.column(groupCol1)
	if gci0.rows != gci1.rows {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, ErrInvalidBatch
	}
	if gci0.rows == 0 || (hasSel && len(sel) == 0) {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, true, nil
	}

	var gCur0, gCur1 dictCodeCursor
	var gdv0, gdv1 dictLikeView
	var numSlots0, numSlots1 int

	gView0, gdv0, numSlots0, hasNull0, nullSlot0, ok, err = initFusedGroupCol(&gci0, &gCur0, &sc.dictOffs)
	if err != nil || !ok {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
	}
	gView1, gdv1, numSlots1, hasNull1, nullSlot1, ok, err = initFusedGroupCol(&gci1, &gCur1, &sc.dictOffsB)
	if err != nil || !ok {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
	}
	if numSlots0 == 0 || numSlots1 == 0 {
		return dstSlots[:0], touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, 0, 0, false, true, nil
	}
	if numSlots0 > maxFused2ColGroupSlots/numSlots1 {
		return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, nil
	}
	totalSlots := numSlots0 * numSlots1
	stride1 = uint32(numSlots1)

	hasValCol := valCol >= 0 && (wantSum || wantMinMax || wantValCount)
	var vci stripeColInfo
	if hasValCol {
		vci = vs.column(valCol)
		if vci.colType != TypeInt64 && vci.colType != TypeDecimal {
			return dstSlots[:0], touched, gView0, gView1, false, false, 0, 0, 0, 0, false, false, nil
		}
	}

	slots = growScratch(dstSlots, totalSlots)
	seen, gen := sc.nextGrpGen(totalSlots)

	// Fast path: dense cache-resident loop for EncDict x EncDict x EncDeltaFOR (mode 0).
	if !hasSel && !gci0.allNull && !gci0.hasNulls && gdv0.enc == EncDict &&
		!gci1.allNull && !gci1.hasNulls && gdv1.enc == EncDict &&
		hasValCol && !vci.allNull && !vci.hasNulls && vci.enc == EncDeltaFOR {
		if fv, fok := vs.RawFORCol(valCol); fok {
			slots, touched, numericUnpacked, overflow, err = fusedGroup2DenseDictFOR(
				gci0.rows, gdv0, gdv1, fv, stride1, totalSlots,
				wantSum, wantMinMax, wantValCount, slots, touched, seen, gen, sc,
			)
			return slots, touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, stride1, numericUnpacked, overflow, err == nil, err
		}
	}

	// General single-pass path covering all dict-like group encodings and all
	// int64/decimal value encodings without intermediate arrays.
	var vRead fusedInt64Reader
	if hasValCol {
		var vok bool
		vok, err = vRead.init(vs, valCol)
		if err != nil || !vok {
			return slots[:0], touched[:0], gView0, gView1, false, false, 0, 0, 0, 0, false, false, err
		}
	}

	count := gci0.rows
	if hasSel {
		count = len(sel)
	}
	for i := range count {
		pr := i
		if hasSel {
			pr = int(sel[i])
			if pr >= gci0.rows {
				return slots[:0], touched[:0], gView0, gView1, false, false, 0, 0, 0, 0, false, false, ErrBoundsExceeded
			}
		}
		c0, n0, e0 := gCur0.codeAt(pr)
		if e0 != nil {
			return slots[:0], touched[:0], gView0, gView1, false, false, 0, 0, 0, 0, false, false, e0
		}
		c1, n1, e1 := gCur1.codeAt(pr)
		if e1 != nil {
			return slots[:0], touched[:0], gView0, gView1, false, false, 0, 0, 0, 0, false, false, e1
		}
		if n0 {
			c0 = nullSlot0
		}
		if n1 {
			c1 = nullSlot1
		}
		slot := c0*stride1 + c1
		if seen[slot] != gen {
			seen[slot] = gen
			touched = append(touched, slot)
			slots[slot] = FusedWeightedGroupSlot{}
		}
		st := &slots[slot]
		rc, carry := bits.Add64(st.RowCount, 1, 0)
		if carry != 0 || rc > 1<<63-1 {
			return slots, touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, stride1, vRead.unpacked, true, true, nil
		}
		st.RowCount = rc
		if !hasValCol {
			continue
		}
		val, vNull, verr := vRead.valAt(pr)
		if verr != nil {
			return slots[:0], touched[:0], gView0, gView1, false, false, 0, 0, 0, 0, false, false, verr
		}
		if vNull {
			continue
		}
		if wantValCount {
			vc, vcCarry := bits.Add64(st.ValCount, 1, 0)
			if vcCarry != 0 || vc > 1<<63-1 {
				return slots, touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, stride1, vRead.unpacked, true, true, nil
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
				return slots, touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, stride1, vRead.unpacked, true, true, nil
			}
			st.Sum = nextSum
		}
	}
	return slots, touched, gView0, gView1, hasNull0, hasNull1, nullSlot0, nullSlot1, stride1, vRead.unpacked, false, true, nil
}

func initFusedGroupCol(ci *stripeColInfo, cur *dictCodeCursor, offsBuf *[]uint32) (
	view DictLikeView, dv dictLikeView, numSlots int, hasNull bool, nullSlot uint32, ok bool, err error,
) {
	if ci.allNull {
		view = DictLikeView{ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}
		cur.init(ci, dictLikeView{})
		return view, dictLikeView{}, 1, true, 0, true, nil
	}
	var offs []uint32
	dv, offs, ok, err = ci.parseDictLikeMeta(*offsBuf)
	*offsBuf = offs
	if err != nil || !ok {
		return view, dv, 0, false, 0, false, err
	}
	view = DictLikeView{dv: dv, ColType: ci.colType, Scale: ci.scale, Rows: ci.rows}
	numSlots = dv.dictCount
	if numSlots == 0 {
		return view, dv, 0, false, 0, true, nil
	}
	nullSlot = uint32(numSlots)
	if ci.hasNulls {
		hasNull = true
		numSlots++
	}
	if !cur.init(ci, dv) {
		return view, dv, 0, false, 0, false, nil
	}
	return view, dv, numSlots, hasNull, nullSlot, true, nil
}

func fusedGroup2DenseDictFOR(
	n int,
	gdv0, gdv1 dictLikeView,
	fv RawFORView,
	stride1 uint32,
	totalSlots int,
	wantSum, wantMinMax, wantValCount bool,
	slots []FusedWeightedGroupSlot,
	touched []uint32,
	seen []uint32,
	gen uint32,
	sc *CompressedOpScratch,
) ([]FusedWeightedGroupSlot, []uint32, uint64, bool, error) {
	bw0, p0 := gdv0.dictPacked()
	bw1, p1 := gdv1.dictPacked()
	var codes0, codes1 []uint32
	isBW8_0 := bw0 == 8
	isBW8_1 := bw1 == 8
	if !isBW8_0 {
		codes0 = sc.ensureU32(n)
		unpackUint32(codes0, p0, bw0)
	}
	if !isBW8_1 {
		codes1 = sc.ensureU32b(n)
		unpackUint32(codes1, p1, bw1)
	}
	vals := sc.ensureI64(n)
	UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
	dc0 := uint32(gdv0.dictCount)
	dc1 := uint32(gdv1.dictCount)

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

	denseSlots := totalSlots <= 256 && n >= totalSlots*4
	if denseSlots {
		clear(slots[:totalSlots])
	}

	for pr := range n {
		var c0, c1 uint32
		if isBW8_0 {
			c0 = uint32(p0[pr])
		} else {
			c0 = codes0[pr]
		}
		if isBW8_1 {
			c1 = uint32(p1[pr])
		} else {
			c1 = codes1[pr]
		}
		if c0 >= dc0 || c1 >= dc1 {
			return slots[:0], touched[:0], 0, false, ErrCorruptStream
		}
		slot := c0*stride1 + c1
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
						for s := range totalSlots {
							if slots[s].RowCount > 0 {
								touched = append(touched, uint32(s))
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
		for s := range totalSlots {
			if slots[s].RowCount > 0 {
				touched = append(touched, uint32(s))
			}
		}
	}
	return slots, touched, uint64(n), false, nil
}
