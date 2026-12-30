package columnbatch

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// checkedAddInt64 returns (a+b, true) when the signed sum fits in int64.
func checkedAddInt64(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, false
	}
	return sum, true
}

// checkedMulAddInt64 computes sum + val*weight with exact signed 128-bit
// intermediate arithmetic and returns (result, true) iff it fits in int64.
func checkedMulAddInt64(sum, val int64, weight uint64) (int64, bool) {
	if weight == 0 || val == 0 {
		return sum, true
	}
	if val > 0 {
		hi, lo := bits.Mul64(uint64(val), weight)
		if hi != 0 || lo > math.MaxInt64 {
			if hi == 0 && sum < 0 {
				// Negative sum might pull a slightly > MaxInt64 product back in range.
				rem := lo - uint64(-sum)
				if rem <= math.MaxInt64 {
					return int64(rem), true
				}
			}
			return 0, false
		}
		return checkedAddInt64(sum, int64(lo))
	}
	// val < 0; absVal fits in uint64 even for math.MinInt64.
	absVal := uint64(-val)
	hi, lo := bits.Mul64(absVal, weight)
	if hi != 0 {
		return 0, false
	}
	const minAbs = uint64(1) << 63
	if lo > minAbs {
		if sum > 0 {
			diff := lo - uint64(sum)
			if diff <= minAbs {
				return -int64(diff), true
			}
		}
		return 0, false
	}
	if lo == minAbs {
		if sum < 0 {
			return 0, false
		}
		if sum == 0 {
			return math.MinInt64, true
		}
		return int64(uint64(sum) - lo), true
	}
	return checkedAddInt64(sum, -int64(lo))
}

func checkedAddFloat64(a, b float64) (float64, bool) {
	sum := a + b
	if math.IsInf(sum, 0) && !math.IsInf(a, 0) && !math.IsInf(b, 0) {
		return 0, false
	}
	return sum, true
}

// EncodedInt64AggResult holds exact single-stripe COUNT/SUM/MIN/MAX computed
// directly over an encoded TypeInt64 or TypeDecimal column.
type EncodedInt64AggResult struct {
	Count    uint64
	Sum      int64
	Min      int64
	Max      int64
	HasValue bool
	Overflow bool
	Unpacked uint64 // numeric values unpacked (1 for Const, runs for RLE, touched dict entries for Dict, rows for FOR)
}

func (r *EncodedInt64AggResult) addVal(v int64, cnt uint64, wantSum bool) {
	if cnt == 0 {
		return
	}
	if !r.HasValue {
		r.Min, r.Max, r.HasValue = v, v, true
	} else {
		if v < r.Min {
			r.Min = v
		}
		if v > r.Max {
			r.Max = v
		}
	}
	r.Count += cnt
	if wantSum && !r.Overflow {
		next, ok := checkedMulAddInt64(r.Sum, v, cnt)
		if !ok {
			r.Overflow = true
		} else {
			r.Sum = next
		}
	}
}

// AggEncodedInt64 computes COUNT, MIN, MAX, and (when wantSum) checked SUM
// directly on EncConst (O(1)), EncRLE (O(runs)), EncDict (O(touched dict
// entries)), or EncFOR (sparse gather or SIMD UnpackFORInt64) inside an
// already-verified stripe with zero heap allocations warm.
//
// Returns (res, false, nil) for encodings that require fallback decoding.
func (vs *VerifiedStripe) AggEncodedInt64(
	colIdx int,
	sel []uint32,
	hasSel bool,
	wantSum bool,
	sc *CompressedOpScratch,
) (res EncodedInt64AggResult, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return res, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return res, false, nil
	}
	if ci.rows == 0 || ci.allNull || (hasSel && len(sel) == 0) {
		return res, true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return res, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		var cnt uint64
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return res, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					cnt++
				}
			}
		} else {
			cnt = ci.nonNullInRange(0, ci.rows)
		}
		if cnt > 0 {
			res.addVal(v, cnt, wantSum)
			res.Unpacked = 1
		}
		return res, true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return res, false, ErrCorruptStream
		}
		row, off, si := 0, 4, 0
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return res, false, ErrCorruptStream
			}
			runEnd := row + runLen
			var cnt uint64
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					if !ci.isNull(int(sel[si])) {
						cnt++
					}
					si++
				}
			} else {
				cnt = ci.nonNullInRange(row, runEnd)
			}
			res.addVal(v, cnt, wantSum)
			row = runEnd
		}
		if row != ci.rows {
			return res, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return res, false, ErrBoundsExceeded
		}
		res.Unpacked = uint64(runs)
		return res, true, nil

	case EncDict:
		fv := DictFreqView{
			Counts:  sc.grpCounts,
			Touched: sc.joinCursor[:0],
		}
		okD, errD := vs.AccumulateDictCodeFreq(colIdx, sel, hasSel, &fv, sc)
		sc.grpCounts = fv.Counts
		sc.joinCursor = fv.Touched
		if errD != nil || !okD {
			return res, false, errD
		}
		for _, code := range fv.Touched {
			res.addVal(fv.Int64At(code), fv.Counts[code], wantSum)
		}
		res.Unpacked = uint64(len(fv.Touched))
		return res, true, nil

	case EncDeltaFOR:
		fv, fok := vs.RawFORCol(colIdx)
		if !fok {
			return res, false, nil
		}
		if hasSel && len(sel)*4 <= ci.rows {
			var unpacked uint64
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return res, false, ErrBoundsExceeded
				}
				if ci.isNull(pr) {
					continue
				}
				v := fv.Base + int64(unpackBitWidthAt(fv.Packed, pr, int(fv.BitWidth)))
				unpacked++
				res.addVal(v, 1, wantSum)
			}
			res.Unpacked = unpacked
			return res, true, nil
		}
		vals := sc.ensureI64(ci.rows)
		UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return res, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					res.addVal(vals[pr], 1, wantSum)
				}
			}
		} else if !ci.hasNulls {
			mn, mx := vals[0], vals[0]
			var sum int64
			overflow := false
			for _, v := range vals {
				if v < mn {
					mn = v
				}
				if v > mx {
					mx = v
				}
				if wantSum && !overflow {
					next, okAdd := checkedAddInt64(sum, v)
					if !okAdd {
						overflow = true
					} else {
						sum = next
					}
				}
			}
			res = EncodedInt64AggResult{
				Count:    uint64(ci.rows),
				Sum:      sum,
				Min:      mn,
				Max:      mx,
				HasValue: true,
				Overflow: overflow,
			}
		} else {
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
					res.addVal(vals[pos+bit], 1, wantSum)
					valid &= valid - 1
				}
				pos += take
			}
		}
		res.Unpacked = uint64(ci.rows)
		return res, true, nil

	case EncDoD:
		dv, dok := vs.RawDoDCol(colIdx)
		if !dok {
			return res, false, nil
		}
		if !wantSum && !hasSel && !ci.hasNulls {
			for b := range dv.NumBlocks {
				_, blockRows, bMin, bMax, allNull, herr := dv.BlockHeader(b)
				if herr != nil {
					return res, false, herr
				}
				if allNull {
					continue
				}
				if !res.HasValue {
					res.Min, res.Max, res.HasValue = bMin, bMax, true
				} else {
					if bMin < res.Min {
						res.Min = bMin
					}
					if bMax > res.Max {
						res.Max = bMax
					}
				}
				res.Count += uint64(blockRows)
			}
			res.Unpacked = 0
			return res, true, nil
		}
		var tmp [dodMiniBlockRows]int64
		var unpacked uint64
		si := 0
		for b := range dv.NumBlocks {
			rowStart, blockRows, bMin, bMax, allNull, herr := dv.BlockHeader(b)
			if herr != nil {
				return res, false, herr
			}
			blockEnd := rowStart + blockRows
			if hasSel {
				bStartSI := si
				for si < len(sel) && int(sel[si]) < blockEnd {
					si++
				}
				if bStartSI == si || allNull {
					continue
				}
				if bMin == bMax && !wantSum {
					nullWord := dv.BlockNullWord(b)
					var cnt uint64
					for k := bStartSI; k < si; k++ {
						pr := int(sel[k])
						if pr < rowStart || pr >= blockEnd {
							return res, false, ErrBoundsExceeded
						}
						if (nullWord>>uint(pr-rowStart))&1 == 0 {
							cnt++
						}
					}
					res.addVal(bMin, cnt, false)
					continue
				}
				if derr := dv.DecodeBlockInto(b, tmp[:blockRows]); derr != nil {
					return res, false, derr
				}
				unpacked += uint64(blockRows)
				nullWord := dv.BlockNullWord(b)
				for k := bStartSI; k < si; k++ {
					pr := int(sel[k])
					if pr < rowStart || pr >= blockEnd {
						return res, false, ErrBoundsExceeded
					}
					local := pr - rowStart
					if (nullWord>>uint(local))&1 == 0 {
						res.addVal(tmp[local], 1, wantSum)
					}
				}
				continue
			}
			if allNull {
				continue
			}
			nullWord := dv.BlockNullWord(b)
			if !wantSum {
				validMask := ^uint64(0)
				if blockRows < 64 {
					validMask = (uint64(1) << uint(blockRows)) - 1
				}
				validMask &^= nullWord
				if validMask == 0 {
					continue
				}
				if !res.HasValue {
					res.Min, res.Max, res.HasValue = bMin, bMax, true
				} else {
					if bMin < res.Min {
						res.Min = bMin
					}
					if bMax > res.Max {
						res.Max = bMax
					}
				}
				res.Count += uint64(bits.OnesCount64(validMask))
				continue
			}
			if bMin == bMax {
				validMask := ^uint64(0)
				if blockRows < 64 {
					validMask = (uint64(1) << uint(blockRows)) - 1
				}
				validMask &^= nullWord
				res.addVal(bMin, uint64(bits.OnesCount64(validMask)), true)
				continue
			}
			if derr := dv.DecodeBlockInto(b, tmp[:blockRows]); derr != nil {
				return res, false, derr
			}
			unpacked += uint64(blockRows)
			for i := range blockRows {
				if (nullWord>>uint(i))&1 == 0 {
					res.addVal(tmp[i], 1, true)
				}
			}
		}
		if hasSel && si < len(sel) {
			return res, false, ErrBoundsExceeded
		}
		res.Unpacked = unpacked
		return res, true, nil

	default:
		return res, false, nil
	}
}

// TimeBucketCount holds an aggregated count for a floor-divided time bucket.
type TimeBucketCount struct {
	Bucket int64
	Count  uint64
}

func floorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if r != 0 && (r < 0) != (b < 0) {
		q--
	}
	return q
}

func rebuildBucketTab(keys []int64, sz int) []uint64 {
	tab := make([]uint64, sz)
	mask := uint64(sz - 1)
	for i, k := range keys {
		h := CanonicalHash64Int64(k) & mask
		for tab[h] != 0 {
			h = (h + 1) & mask
		}
		tab[h] = uint64(i + 1)
	}
	return tab
}

func (sc *CompressedOpScratch) addBucketCount(bucket int64, delta uint64) {
	if delta == 0 {
		return
	}
	// Small bucket counts: linear scan is faster and 0 allocs.
	if len(sc.bucketKeys) < 64 {
		for i, k := range sc.bucketKeys {
			if k == bucket {
				sc.bucketCnts[i] += delta
				return
			}
		}
		sc.bucketKeys = append(sc.bucketKeys, bucket)
		sc.bucketCnts = append(sc.bucketCnts, delta)
		return
	}
	if len(sc.bucketTab) == 0 {
		sc.bucketTab = rebuildBucketTab(sc.bucketKeys, 256)
	} else if (len(sc.bucketKeys)+1)*2 > len(sc.bucketTab) {
		sc.bucketTab = rebuildBucketTab(sc.bucketKeys, len(sc.bucketTab)*2)
	}
	mask := uint64(len(sc.bucketTab) - 1)
	h := CanonicalHash64Int64(bucket) & mask
	for {
		slot := sc.bucketTab[h]
		if slot == 0 {
			idx := len(sc.bucketKeys)
			sc.bucketKeys = append(sc.bucketKeys, bucket)
			sc.bucketCnts = append(sc.bucketCnts, delta)
			sc.bucketTab[h] = uint64(idx + 1)
			return
		}
		idx := int(slot - 1)
		if sc.bucketKeys[idx] == bucket {
			sc.bucketCnts[idx] += delta
			return
		}
		h = (h + 1) & mask
	}
}

func sortBuckets(dst []TimeBucketCount) {
	// Insertion sort for small slices, heapsort for large (0 allocs).
	n := len(dst)
	if n <= 32 {
		for i := 1; i < n; i++ {
			k := dst[i]
			j := i - 1
			for j >= 0 && dst[j].Bucket > k.Bucket {
				dst[j+1] = dst[j]
				j--
			}
			dst[j+1] = k
		}
		return
	}
	siftDown := func(lo, hi int) {
		root := lo
		for {
			child := 2*root + 1
			if child >= hi {
				break
			}
			if child+1 < hi && dst[child].Bucket < dst[child+1].Bucket {
				child++
			}
			if dst[root].Bucket >= dst[child].Bucket {
				break
			}
			dst[root], dst[child] = dst[child], dst[root]
			root = child
		}
	}
	for i := (n - 2) / 2; i >= 0; i-- {
		siftDown(i, n)
	}
	for end := n - 1; end > 0; end-- {
		dst[0], dst[end] = dst[end], dst[0]
		siftDown(0, end)
	}
}

// AggregateEncodedTimeBuckets aggregates non-null timestamp counts into
// floor-divided buckets of size bucketWidth directly on encoded stripes.
// On EncDoD, when floorDiv(minVal, bucketWidth) == floorDiv(maxVal, bucketWidth),
// the mini-block's non-null count is added in O(1) without decoding timestamps!
func AggregateEncodedTimeBuckets(
	stripe []byte,
	colIdx int,
	bucketWidth int64,
	dst []TimeBucketCount,
	sc *CompressedOpScratch,
) ([]TimeBucketCount, bool, error) {
	dst = dst[:0]
	if bucketWidth <= 0 {
		return dst, false, ErrInvalidBatch
	}
	ci, err := locateStripeCol(stripe, colIdx)
	if err != nil {
		return dst, false, err
	}
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return dst, false, nil
	}
	if ci.rows == 0 || ci.allNull || ci.enc == EncAllNull {
		return dst, true, nil
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	sc.bucketKeys = sc.bucketKeys[:0]
	sc.bucketCnts = sc.bucketCnts[:0]
	if len(sc.bucketTab) > 0 {
		clear(sc.bucketTab)
	}

	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return dst, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		var cnt uint64
		if !ci.hasNulls {
			cnt = uint64(ci.rows)
		} else {
			nw := NullWords(ci.rows)
			for w := 0; w < nw; w++ {
				br := min(ci.rows-(w<<6), 64)
				cnt += uint64(br - bits.OnesCount64(ci.nullWord(w, br)))
			}
		}
		if cnt > 0 {
			dst = append(dst, TimeBucketCount{Bucket: floorDivInt64(v, bucketWidth), Count: cnt})
		}
		return dst, true, nil

	case EncDoD:
		numBlocks, blocksStart, err := validateDoDHeader(ci.data, ci.rows)
		if err != nil {
			return dst, false, err
		}
		var tmp [dodMiniBlockRows]int64
		for b := 0; b < numBlocks; b++ {
			blockData, err := dodBlockSlice(ci.data, numBlocks, blocksStart, b)
			if err != nil {
				return dst, false, err
			}
			rowStart := b << 6
			blockRows := min(ci.rows-rowStart, dodMiniBlockRows)
			nullWord := ci.nullWord(b, blockRows)
			validMask := ^uint64(0)
			if blockRows < 64 {
				validMask = (uint64(1) << uint(blockRows)) - 1
			}
			validMask &^= nullWord
			if validMask == 0 {
				continue
			}

			minVal := int64(binary.LittleEndian.Uint64(blockData[16:24]))
			maxVal := int64(binary.LittleEndian.Uint64(blockData[24:32]))
			if minVal > maxVal {
				return dst, false, ErrCorruptStream
			}
			bMin := floorDivInt64(minVal, bucketWidth)
			bMax := floorDivInt64(maxVal, bucketWidth)
			if bMin == bMax {
				// Entire mini-block maps to a single bucket: O(1) without decoding!
				sc.addBucketCount(bMin, uint64(bits.OnesCount64(validMask)))
				continue
			}
			if _, _, err := decodeDoDBlock(blockData, blockRows, nullWord, tmp[:blockRows]); err != nil {
				return dst, false, err
			}
			for validMask != 0 {
				bit := bits.TrailingZeros64(validMask)
				sc.addBucketCount(floorDivInt64(tmp[bit], bucketWidth), 1)
				validMask &= validMask - 1
			}
		}

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return dst, false, ErrCorruptStream
		}
		row := 0
		off := 4
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return dst, false, ErrCorruptStream
			}
			cnt := ci.nonNullInRange(row, row+runLen)
			sc.addBucketCount(floorDivInt64(v, bucketWidth), cnt)
			row += runLen
		}
		if row != ci.rows {
			return dst, false, ErrCorruptStream
		}

	case EncDeltaFOR:
		vals := sc.ensureI64(ci.rows)
		var col Column
		col.I64 = vals
		if err := sc.wideBatch.decodeInt64Column(&col, EncDeltaFOR, ci.rows, ci.data); err != nil {
			return dst, false, err
		}
		for i := 0; i < ci.rows; i++ {
			if !ci.isNull(i) {
				sc.addBucketCount(floorDivInt64(vals[i], bucketWidth), 1)
			}
		}

	default:
		return dst, false, nil
	}

	for i := range sc.bucketKeys {
		dst = append(dst, TimeBucketCount{Bucket: sc.bucketKeys[i], Count: sc.bucketCnts[i]})
	}
	sortBuckets(dst)
	return dst, true, nil
}

// DictAggOp selects the aggregate computed by GroupByEncodedDict.
type DictAggOp uint8

const (
	DictAggCount DictAggOp = iota
	DictAggSumInt64
	DictAggMinInt64
	DictAggMaxInt64
	DictAggSumFloat64
	DictAggMinFloat64
	DictAggMaxFloat64
)

// DictGroupAgg holds the per-group aggregate indexed by an EncDict/EncRLE/EncConst code.
type DictGroupAgg struct {
	Code     uint32
	Count    uint64
	IntVal   int64
	FloatVal float64
}

func rawFORFromColInfo(ci *stripeColInfo) (RawFORView, bool) {
	if ci.colType != TypeInt64 || ci.enc != EncDeltaFOR || ci.allNull || len(ci.data) < 10 || ci.data[0] != 0 {
		return RawFORView{}, false
	}
	bw := ci.data[1]
	if bw > 64 {
		return RawFORView{}, false
	}
	packed := ci.data[10:]
	if len(packed) != packedByteLen(ci.rows, int(bw)) {
		return RawFORView{}, false
	}
	return RawFORView{
		Rows:     ci.rows,
		Base:     int64(binary.LittleEndian.Uint64(ci.data[2:10])),
		BitWidth: bw,
		Packed:   packed,
		HasNulls: ci.hasNulls,
		AllNull:  ci.allNull,
		NullData: ci.nullData,
	}, true
}

func aggEncodedInt64Col(
	ci *stripeColInfo,
	sel []uint32,
	hasSel bool,
	wantSum bool,
	sc *CompressedOpScratch,
) (res EncodedInt64AggResult, ok bool, err error) {
	var single [1]stripeColInfo
	single[0] = *ci
	vs := VerifiedStripe{cols: single[:]}
	return vs.AggEncodedInt64(0, sel, hasSel, wantSum, sc)
}

func groupByEncodedDictCols(
	gci *stripeColInfo,
	aci *stripeColInfo,
	aggOp DictAggOp,
	sel []uint32,
	hasSel bool,
	dst []DictGroupAgg,
	sc *CompressedOpScratch,
) (out []DictGroupAgg, groupView DictLikeView, nullGroup DictGroupAgg, hasNullGroup, overflow, ok bool, err error) {
	dst = dst[:0]
	if aggOp > DictAggMaxFloat64 {
		return dst, groupView, nullGroup, false, false, false, ErrInvalidBatch
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	if gci.colType != TypeBytes && gci.colType != TypeInt64 && gci.colType != TypeDecimal {
		return dst, groupView, nullGroup, false, false, false, nil
	}
	if gci.enc != EncDict && gci.enc != EncConst && !(gci.enc == EncRLE && gci.colType == TypeBytes) {
		return dst, groupView, nullGroup, false, false, false, nil
	}
	if gci.rows == 0 || (hasSel && len(sel) == 0) {
		return dst, groupView, nullGroup, false, false, true, nil
	}
	if aci != nil {
		switch aggOp {
		case DictAggSumInt64, DictAggMinInt64, DictAggMaxInt64:
			if aci.colType != TypeInt64 && aci.colType != TypeDecimal {
				return dst, groupView, nullGroup, false, false, false, nil
			}
		case DictAggSumFloat64, DictAggMinFloat64, DictAggMaxFloat64:
			if aci.colType != TypeFloat64 {
				return dst, groupView, nullGroup, false, false, false, nil
			}
		}
		if aci.allNull {
			return dst, groupView, nullGroup, false, false, true, nil
		}
	}

	// Special case: all-null group key — every surviving non-null measure row goes into nullGroup.
	if gci.allNull {
		if aggOp == DictAggCount {
			var cnt uint64
			if hasSel {
				for _, prU32 := range sel {
					pr := int(prU32)
					if pr >= gci.rows {
						return dst, groupView, nullGroup, false, false, false, ErrBoundsExceeded
					}
					if aci == nil || !aci.isNull(pr) {
						cnt++
					}
				}
			} else if aci == nil {
				cnt = uint64(gci.rows)
			} else {
				cnt = aci.nonNullInRange(0, aci.rows)
			}
			if cnt > 0 {
				return dst, groupView, DictGroupAgg{Count: cnt}, true, false, true, nil
			}
			return dst, groupView, nullGroup, false, false, true, nil
		}
		if aggOp >= DictAggSumInt64 && aggOp <= DictAggMaxInt64 {
			ar, okA, errA := aggEncodedInt64Col(aci, sel, hasSel, aggOp == DictAggSumInt64, sc)
			if errA != nil {
				return dst, groupView, nullGroup, false, false, false, errA
			}
			if okA {
				if ar.Overflow {
					return dst, groupView, nullGroup, false, true, false, nil
				}
				if ar.Count == 0 {
					return dst, groupView, nullGroup, false, false, true, nil
				}
				val := ar.Sum
				switch aggOp {
				case DictAggMinInt64:
					val = ar.Min
				case DictAggMaxInt64:
					val = ar.Max
				}
				return dst, groupView, DictGroupAgg{Count: ar.Count, IntVal: val}, true, false, true, nil
			}
		}
	}

	dictCount := 1
	var dv dictLikeView
	var codes []uint32
	if gci.enc != EncConst {
		var offs []uint32
		var okD bool
		dv, offs, okD, err = gci.parseDictLikeMeta(sc.dictOffs)
		sc.dictOffs = offs
		if err != nil || !okD {
			return dst, groupView, nullGroup, false, false, false, err
		}
		dictCount = dv.dictCount
		groupView = DictLikeView{dv: dv, ColType: gci.colType, Scale: gci.scale, Rows: gci.rows}
		if gci.enc == EncDict {
			bw, packed := dv.dictPacked()
			if !hasSel || len(sel)*4 > gci.rows {
				codes = sc.ensureU32(gci.rows)
				unpackUint32(codes, packed, bw)
			}
		}
	} else {
		dv.enc = EncConst
		dv.colType = gci.colType
		dv.dictCount = 1
		if gci.colType == TypeBytes {
			dv.constBytes = gci.data
		} else {
			if len(gci.data) != 8 {
				return dst, groupView, nullGroup, false, false, false, ErrCorruptStream
			}
			dv.constI64 = int64(binary.LittleEndian.Uint64(gci.data))
		}
		groupView = DictLikeView{dv: dv, ColType: gci.colType, Scale: gci.scale, Rows: gci.rows}
	}

	sc.grpCounts = growScratch(sc.grpCounts, dictCount)
	clear(sc.grpCounts)
	groups := dictGroups{key: gci, codes: codes, runs: dv.rleData, counts: sc.grpCounts}
	constInt := aci != nil && aci.enc == EncConst && !aci.hasNulls &&
		aggOp >= DictAggSumInt64 && aggOp <= DictAggMaxInt64
	if aggOp == DictAggCount || constInt {
		var constVal int64
		if constInt {
			if len(aci.data) != 8 {
				return dst, groupView, nullGroup, false, false, false, ErrCorruptStream
			}
			constVal = int64(binary.LittleEndian.Uint64(aci.data))
		}
		var nullCnt uint64
		if err = groups.countSelected(aci, &dv, hasSel, sel, &nullCnt); err != nil {
			return dst, groupView, nullGroup, false, false, false, err
		}
		if nullCnt > 0 {
			val := constVal
			if aggOp == DictAggSumInt64 {
				var okM bool
				if val, okM = checkedMulAddInt64(0, constVal, nullCnt); !okM {
					return dst, groupView, nullGroup, false, true, false, nil
				}
			}
			nullGroup = DictGroupAgg{Count: nullCnt, IntVal: val}
			hasNullGroup = true
		}
		for d, count := range groups.counts {
			if count == 0 {
				continue
			}
			value := constVal
			if aggOp == DictAggSumInt64 {
				var okM bool
				if value, okM = checkedMulAddInt64(0, constVal, count); !okM {
					return dst, groupView, nullGroup, false, true, false, nil
				}
			}
			dst = append(dst, DictGroupAgg{Code: uint32(d), Count: count, IntVal: value})
		}
		return dst, groupView, nullGroup, hasNullGroup, false, true, nil
	}

	if aci.colType == TypeFloat64 {
		vals := sc.ensureF64(aci.rows)
		ac := Column{Type: aci.colType, Rows: aci.rows, F64: vals}
		if err = sc.wideBatch.decodeFloat64Column(&ac, aci.enc, aci.rows, aci.data); err != nil {
			return dst, groupView, nullGroup, false, false, false, err
		}
		sc.grpF64 = growScratch(sc.grpF64, dictCount)
		acc := dictAccumulator[float64]{values: ac.F64, results: sc.grpF64, op: aggOp}
		if err = acc.aggregateSelected(&groups, aci, &dv, hasSel, sel, &nullGroup, &hasNullGroup, &overflow); err != nil {
			return dst, groupView, nullGroup, false, false, false, err
		}
		if overflow {
			return dst, groupView, nullGroup, false, true, false, nil
		}
		for d, count := range groups.counts {
			if count != 0 {
				dst = append(dst, DictGroupAgg{Code: uint32(d), Count: count, FloatVal: sc.grpF64[d]})
			}
		}
		return dst, groupView, nullGroup, hasNullGroup, false, true, nil
	}

	// Int64 / Decimal measure.
	var vals []int64
	var forView RawFORView
	sparseFOR := false
	if aci.enc == EncDeltaFOR && hasSel && len(sel)*4 <= aci.rows {
		forView, sparseFOR = rawFORFromColInfo(aci)
	}
	if !sparseFOR {
		vals = sc.ensureI64(aci.rows)
		ac := Column{Type: aci.colType, Rows: aci.rows, I64: vals}
		if err = sc.wideBatch.decodeInt64Column(&ac, aci.enc, aci.rows, aci.data); err != nil {
			return dst, groupView, nullGroup, false, false, false, err
		}
		vals = ac.I64
	}
	sc.grpI64 = growScratch(sc.grpI64, dictCount)
	if sparseFOR {
		bw, packed := dv.dictPacked()
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= gci.rows {
				return dst, groupView, nullGroup, false, false, false, ErrBoundsExceeded
			}
			if aci.isNull(pr) {
				continue
			}
			v := forView.Base + int64(unpackBitWidthAt(forView.Packed, pr, int(forView.BitWidth)))
			if gci.isNull(pr) {
				var okC bool
				nullGroup.IntVal, okC = combineInt64Agg(aggOp, nullGroup.IntVal, v, nullGroup.Count)
				if !okC {
					return dst, groupView, nullGroup, false, true, false, nil
				}
				nullGroup.Count++
				hasNullGroup = true
				continue
			}
			var code uint32
			if gci.enc == EncDict {
				if len(codes) > 0 {
					code = codes[pr]
				} else {
					code = uint32(unpackBitWidthAt(packed, pr, bw))
				}
			} else if gci.enc == EncRLE {
				row := 0
				found := false
				for off := 0; off < len(groups.runs); off += 4 {
					end, rc, rerr := groups.runAt(off, row)
					if rerr != nil {
						return dst, groupView, nullGroup, false, false, false, rerr
					}
					if pr < end {
						code = rc
						found = true
						break
					}
					row = end
				}
				if !found {
					return dst, groupView, nullGroup, false, false, false, ErrCorruptStream
				}
			}
			if code >= uint32(len(groups.counts)) {
				return dst, groupView, nullGroup, false, false, false, ErrCorruptStream
			}
			var okC bool
			sc.grpI64[code], okC = combineInt64Agg(aggOp, sc.grpI64[code], v, groups.counts[code])
			if !okC {
				return dst, groupView, nullGroup, false, true, false, nil
			}
			groups.counts[code]++
		}
	} else {
		acc := dictAccumulator[int64]{values: vals, results: sc.grpI64, op: aggOp}
		if err = acc.aggregateSelected(&groups, aci, &dv, hasSel, sel, &nullGroup, &hasNullGroup, &overflow); err != nil {
			return dst, groupView, nullGroup, false, false, false, err
		}
		if overflow {
			return dst, groupView, nullGroup, false, true, false, nil
		}
	}
	for d, count := range groups.counts {
		if count != 0 {
			dst = append(dst, DictGroupAgg{Code: uint32(d), Count: count, IntVal: sc.grpI64[d]})
		}
	}
	return dst, groupView, nullGroup, hasNullGroup, false, true, nil
}

// GroupByEncodedDict performs COUNT/SUM/MIN/MAX directly indexed by EncDict
// integer code, EncRLE runs (O(runs) for COUNT), or EncConst (O(1)) without
// decoding group-key strings. Returns (out, groupView, nullGroup, hasNullGroup,
// overflow, ok, err). When hasNullGroup is true, nullGroup holds the aggregate
// over selected rows whose group key is NULL.
func (vs *VerifiedStripe) GroupByEncodedDict(
	groupCol int,
	aggCol int,
	aggOp DictAggOp,
	sel []uint32,
	hasSel bool,
	dst []DictGroupAgg,
	sc *CompressedOpScratch,
) (out []DictGroupAgg, groupView DictLikeView, nullGroup DictGroupAgg, hasNullGroup, overflow, ok bool, err error) {
	if groupCol < 0 || groupCol >= len(vs.cols) {
		return dst[:0], groupView, nullGroup, false, false, false, ErrBoundsExceeded
	}
	var aci *stripeColInfo
	if aggOp != DictAggCount || aggCol >= 0 {
		if aggCol < 0 || aggCol >= len(vs.cols) {
			return dst[:0], groupView, nullGroup, false, false, false, ErrBoundsExceeded
		}
		aci = &vs.cols[aggCol]
	}
	return groupByEncodedDictCols(&vs.cols[groupCol], aci, aggOp, sel, hasSel, dst, sc)
}

// GroupByEncodedDict performs COUNT/SUM/MIN/MAX directly indexed by EncDict
// integer code, EncRLE runs (O(runs) for COUNT!), or EncConst (O(1)!) without
// decoding group-key strings.
func GroupByEncodedDict(
	stripe []byte,
	groupCol int,
	aggCol int,
	aggOp DictAggOp,
	dst []DictGroupAgg,
	sc *CompressedOpScratch,
) ([]DictGroupAgg, bool, error) {
	gci, err := locateStripeCol(stripe, groupCol)
	if err != nil {
		return dst[:0], false, err
	}
	var aciPtr *stripeColInfo
	var aci stripeColInfo
	if aggOp != DictAggCount || aggCol >= 0 {
		aci, err = locateStripeCol(stripe, aggCol)
		if err != nil {
			return dst[:0], false, err
		}
		aciPtr = &aci
	}
	out, _, _, _, overflow, ok, err := groupByEncodedDictCols(&gci, aciPtr, aggOp, nil, false, dst, sc)
	if err != nil || !ok || overflow {
		return out[:0], false, err
	}
	return out, true, nil
}

func combineInt64Agg(op DictAggOp, prev, v int64, count uint64) (int64, bool) {
	if count == 0 {
		return v, true
	}
	switch op {
	case DictAggSumInt64:
		return checkedAddInt64(prev, v)
	case DictAggMinInt64:
		if v < prev {
			return v, true
		}
		return prev, true
	case DictAggMaxInt64:
		if v > prev {
			return v, true
		}
		return prev, true
	default:
		return prev, true
	}
}

func combineFloat64Agg(op DictAggOp, prev, v float64, count uint64) (float64, bool) {
	if count == 0 {
		return v, true
	}
	switch op {
	case DictAggSumFloat64:
		return checkedAddFloat64(prev, v)
	case DictAggMinFloat64:
		if v < prev {
			return v, true
		}
		return prev, true
	case DictAggMaxFloat64:
		if v > prev {
			return v, true
		}
		return prev, true
	default:
		return prev, true
	}
}

type dictGroups struct {
	key    *stripeColInfo
	codes  []uint32
	runs   []byte
	counts []uint64
}

func (g *dictGroups) countSelected(values *stripeColInfo, dv *dictLikeView, hasSel bool, sel []uint32, nullCnt *uint64) error {
	key := g.key
	isValNull := func(row int) bool {
		return values != nil && values.isNull(row)
	}
	if !hasSel {
		countRange := func(start, end int) uint64 {
			if values == nil || !values.hasNulls {
				return key.nonNullInRange(start, end)
			}
			var n uint64
			for i := start; i < end; i++ {
				if !key.isNull(i) && !values.isNull(i) {
					n++
				}
			}
			return n
		}
		if key.hasNulls {
			for i := range key.rows {
				if key.isNull(i) && !isValNull(i) {
					*nullCnt++
				}
			}
		}
		switch key.enc {
		case EncConst:
			g.counts[0] = countRange(0, key.rows)
		case EncRLE:
			row := 0
			for off := 0; off < len(g.runs); off += 4 {
				end, code, err := g.runAt(off, row)
				if err != nil {
					return err
				}
				g.counts[code] += countRange(row, end)
				row = end
			}
			if row != key.rows {
				return ErrCorruptStream
			}
		case EncDict:
			for i, code := range g.codes {
				if key.isNull(i) || isValNull(i) {
					continue
				}
				if code >= uint32(len(g.counts)) {
					return ErrCorruptStream
				}
				g.counts[code]++
			}
		}
		return nil
	}

	switch key.enc {
	case EncConst:
		var n uint64
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= key.rows {
				return ErrBoundsExceeded
			}
			if isValNull(pr) {
				continue
			}
			if key.isNull(pr) {
				*nullCnt++
				continue
			}
			n++
		}
		g.counts[0] = n
	case EncRLE:
		row, si := 0, 0
		for off := 0; off < len(g.runs); off += 4 {
			end, code, err := g.runAt(off, row)
			if err != nil {
				return err
			}
			for si < len(sel) && int(sel[si]) < end {
				pr := int(sel[si])
				si++
				if isValNull(pr) {
					continue
				}
				if key.isNull(pr) {
					*nullCnt++
					continue
				}
				g.counts[code]++
			}
			row = end
		}
		if row != key.rows {
			return ErrCorruptStream
		}
		if si < len(sel) {
			return ErrBoundsExceeded
		}
	case EncDict:
		bw, packed := dv.dictPacked()
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= key.rows {
				return ErrBoundsExceeded
			}
			if isValNull(pr) {
				continue
			}
			if key.isNull(pr) {
				*nullCnt++
				continue
			}
			var code uint32
			if len(g.codes) > 0 {
				code = g.codes[pr]
			} else {
				code = uint32(unpackBitWidthAt(packed, pr, bw))
			}
			if code >= uint32(len(g.counts)) {
				return ErrCorruptStream
			}
			g.counts[code]++
		}
	}
	return nil
}

// parseRLEBytesMeta has already verified the stream contains whole runs.
func (g *dictGroups) runAt(off, row int) (int, uint32, error) {
	end := row + int(binary.LittleEndian.Uint16(g.runs[off:]))
	code := uint32(binary.LittleEndian.Uint16(g.runs[off+2:]))
	if end == row || end > g.key.rows || code >= uint32(len(g.counts)) {
		return 0, 0, ErrCorruptStream
	}
	return end, code, nil
}

type dictAccumulator[T int64 | float64] struct {
	values, results []T
	op              DictAggOp
}

func (a *dictAccumulator[T]) combineChecked(prev, v T, count uint64) (T, bool) {
	switch a.op {
	case DictAggSumInt64, DictAggMinInt64, DictAggMaxInt64:
		r, ok := combineInt64Agg(a.op, int64(prev), int64(v), count)
		return T(r), ok
	default:
		r, ok := combineFloat64Agg(a.op, float64(prev), float64(v), count)
		return T(r), ok
	}
}

func (a *dictAccumulator[T]) addNullGroupRow(nullGroup *DictGroupAgg, hasNull *bool, v T) bool {
	*hasNull = true
	if a.op >= DictAggSumInt64 && a.op <= DictAggMaxInt64 {
		next, ok := combineInt64Agg(a.op, nullGroup.IntVal, int64(v), nullGroup.Count)
		if !ok {
			return false
		}
		nullGroup.IntVal = next
		nullGroup.Count++
		return true
	}
	next, ok := combineFloat64Agg(a.op, nullGroup.FloatVal, float64(v), nullGroup.Count)
	if !ok {
		return false
	}
	nullGroup.FloatVal = next
	nullGroup.Count++
	return true
}

func (a *dictAccumulator[T]) aggregateSelected(
	g *dictGroups,
	values *stripeColInfo,
	dv *dictLikeView,
	hasSel bool,
	sel []uint32,
	nullGroup *DictGroupAgg,
	hasNull *bool,
	overflow *bool,
) error {
	vals, results := a.values, a.results
	key := g.key
	addRow := func(code uint32, row int) bool {
		if values.isNull(row) {
			return true
		}
		if key.isNull(row) {
			if !a.addNullGroupRow(nullGroup, hasNull, vals[row]) {
				*overflow = true
				return false
			}
			return true
		}
		next, ok := a.combineChecked(results[code], vals[row], g.counts[code])
		if !ok {
			*overflow = true
			return false
		}
		results[code] = next
		g.counts[code]++
		return true
	}

	if !hasSel {
		switch key.enc {
		case EncConst:
			for row := 0; row < key.rows; row++ {
				if !addRow(0, row) {
					return nil
				}
			}
		case EncRLE:
			row := 0
			for off := 0; off < len(g.runs); off += 4 {
				end, code, err := g.runAt(off, row)
				if err != nil {
					return err
				}
				for r := row; r < end; r++ {
					if !addRow(code, r) {
						return nil
					}
				}
				row = end
			}
			if row != key.rows {
				return ErrCorruptStream
			}
		case EncDict:
			for i, code := range g.codes {
				if code >= uint32(len(g.counts)) && !key.isNull(i) && !values.isNull(i) {
					return ErrCorruptStream
				}
				if !addRow(code, i) {
					return nil
				}
			}
		}
		return nil
	}

	switch key.enc {
	case EncConst:
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= key.rows {
				return ErrBoundsExceeded
			}
			if !addRow(0, pr) {
				return nil
			}
		}
	case EncRLE:
		row, si := 0, 0
		for off := 0; off < len(g.runs); off += 4 {
			end, code, err := g.runAt(off, row)
			if err != nil {
				return err
			}
			for si < len(sel) && int(sel[si]) < end {
				pr := int(sel[si])
				si++
				if !addRow(code, pr) {
					return nil
				}
			}
			row = end
		}
		if row != key.rows {
			return ErrCorruptStream
		}
		if si < len(sel) {
			return ErrBoundsExceeded
		}
	case EncDict:
		bw, packed := dv.dictPacked()
		for _, prU32 := range sel {
			pr := int(prU32)
			if pr >= key.rows {
				return ErrBoundsExceeded
			}
			if values.isNull(pr) {
				continue
			}
			if key.isNull(pr) {
				if !a.addNullGroupRow(nullGroup, hasNull, vals[pr]) {
					*overflow = true
					return nil
				}
				continue
			}
			var code uint32
			if len(g.codes) > 0 {
				code = g.codes[pr]
			} else {
				code = uint32(unpackBitWidthAt(packed, pr, bw))
			}
			if code >= uint32(len(g.counts)) {
				return ErrCorruptStream
			}
			next, ok := a.combineChecked(results[code], vals[pr], g.counts[code])
			if !ok {
				*overflow = true
				return nil
			}
			results[code] = next
			g.counts[code]++
		}
	}
	return nil
}

// EncodedFloat64AggResult holds single-stripe COUNT/SUM/MIN/MAX computed
// directly over an encoded TypeFloat64 column using PostgreSQL float8 NaN
// ordering (NaN > all non-NaN values).
type EncodedFloat64AggResult struct {
	Count    uint64
	Sum      float64
	Min      float64
	Max      float64
	HasValue bool
	Overflow bool
	Unpacked uint64
}

func pgFloat64LT(a, b float64) bool {
	if math.IsNaN(a) {
		return false
	}
	if math.IsNaN(b) {
		return true
	}
	return a < b
}

func pgFloat64GT(a, b float64) bool {
	if math.IsNaN(b) {
		return false
	}
	if math.IsNaN(a) {
		return true
	}
	return a > b
}

func (r *EncodedFloat64AggResult) addVal(v float64, cnt uint64, wantSum bool) {
	if cnt == 0 {
		return
	}
	if !r.HasValue {
		r.Min, r.Max, r.HasValue = v, v, true
	} else {
		if pgFloat64LT(v, r.Min) {
			r.Min = v
		}
		if pgFloat64GT(v, r.Max) {
			r.Max = v
		}
	}
	r.Count += cnt
	if wantSum && !r.Overflow {
		if cnt == 1 || math.IsNaN(v) || math.IsNaN(r.Sum) || v == 0 || math.IsInf(v, 0) {
			next, ok := checkedAddFloat64(r.Sum, v)
			if !ok {
				r.Overflow = true
			} else {
				r.Sum = next
			}
			return
		}
		prod := v * float64(cnt)
		if math.IsInf(prod, 0) {
			r.Overflow = true
			return
		}
		next, ok := checkedAddFloat64(r.Sum, prod)
		if !ok {
			r.Overflow = true
		} else {
			r.Sum = next
		}
	}
}

// AggEncodedFloat64 computes COUNT, MIN, MAX (PostgreSQL NaN ordering), and
// (when wantSum) checked SUM directly over EncConst, EncRLE, or EncALP
// TypeFloat64 columns inside an already-verified stripe with zero heap allocs warm.
//
// On EncALP with zero exceptions, MIN/MAX run purely on integer mantissas and
// SUM accumulates mantissas in exact 128-bit integer arithmetic when |sumM| <= 2^53
// (exact for exp == 0 and single-rounded decimal sum for exp > 0). Otherwise it
// falls back to per-row alpDequantize with exception overrides.
func (vs *VerifiedStripe) AggEncodedFloat64(
	colIdx int,
	sel []uint32,
	hasSel bool,
	wantSum bool,
	sc *CompressedOpScratch,
) (res EncodedFloat64AggResult, ok bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return res, false, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeFloat64 {
		return res, false, nil
	}
	if ci.rows == 0 || ci.allNull || (hasSel && len(sel) == 0) {
		return res, true, nil
	}
	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return res, false, ErrCorruptStream
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(ci.data))
		var cnt uint64
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return res, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					cnt++
				}
			}
		} else {
			cnt = ci.nonNullInRange(0, ci.rows)
		}
		if cnt > 0 {
			res.addVal(v, cnt, wantSum)
			res.Unpacked = 1
		}
		return res, true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return res, false, ErrCorruptStream
		}
		row, off, si := 0, 4, 0
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			v := math.Float64frombits(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return res, false, ErrCorruptStream
			}
			runEnd := row + runLen
			var cnt uint64
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					if !ci.isNull(int(sel[si])) {
						cnt++
					}
					si++
				}
			} else {
				cnt = ci.nonNullInRange(row, runEnd)
			}
			res.addVal(v, cnt, wantSum)
			row = runEnd
		}
		if row != ci.rows {
			return res, false, ErrCorruptStream
		}
		if hasSel && si < len(sel) {
			return res, false, ErrBoundsExceeded
		}
		res.Unpacked = uint64(runs)
		return res, true, nil

	case EncALP:
		m, merr := parseALPMeta(ci.data, ci.rows)
		if merr != nil {
			return res, false, merr
		}
		// Integer-domain fast path when there are no exceptions.
		if m.excCount == 0 {
			var mnM, mxM, sumM int64
			var cnt uint64
			sumOv := false
			hasVal := false
			addM := func(mv int64) {
				if !hasVal {
					mnM, mxM, hasVal = mv, mv, true
				} else {
					if mv < mnM {
						mnM = mv
					}
					if mv > mxM {
						mxM = mv
					}
				}
				cnt++
				if wantSum && !sumOv {
					next, okAdd := checkedAddInt64(sumM, mv)
					if !okAdd {
						sumOv = true
					} else {
						sumM = next
					}
				}
			}
			if m.mode == 0 && hasSel && len(sel)*4 <= ci.rows {
				for _, prU32 := range sel {
					pr := int(prU32)
					if pr >= ci.rows {
						return res, false, ErrBoundsExceeded
					}
					if !ci.isNull(pr) {
						addM(m.minM + int64(unpackBitWidthAt(m.packed, pr, m.bw)))
					}
				}
				res.Unpacked = cnt
			} else {
				mant := sc.ensureI64(ci.rows)
				m.unpackMantissas(mant)
				if hasSel {
					for _, prU32 := range sel {
						pr := int(prU32)
						if pr >= ci.rows {
							return res, false, ErrBoundsExceeded
						}
						if !ci.isNull(pr) {
							addM(mant[pr])
						}
					}
				} else if !ci.hasNulls {
					for _, mv := range mant {
						addM(mv)
					}
				} else {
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
							addM(mant[pos+bit])
							valid &= valid - 1
						}
						pos += take
					}
				}
				res.Unpacked = uint64(ci.rows)
			}
			if !hasVal {
				return res, true, nil
			}
			if !wantSum || (!sumOv && sumM >= alpMinSafeMantissa && sumM <= alpMaxSafeMantissa) {
				res.Count = cnt
				res.Min = alpDequantize(mnM, m.exp, m.fac)
				res.Max = alpDequantize(mxM, m.exp, m.fac)
				res.HasValue = true
				if wantSum {
					sv := alpDequantize(sumM, m.exp, m.fac)
					if math.IsInf(sv, 0) {
						res.Overflow = true
					} else {
						res.Sum = sv
					}
				}
				return res, true, nil
			}
			// Fall through to float64 accumulation if integer sum exceeded 2^53.
			res = EncodedFloat64AggResult{}
		}

		// General ALP path (exceptions or integer mantissa sum > 2^53).
		mant := sc.ensureI64(ci.rows)
		m.unpackMantissas(mant)
		vals := sc.ensureF64(ci.rows)
		for i, mv := range mant {
			vals[i] = alpDequantize(mv, m.exp, m.fac)
		}
		for k := range m.excCount {
			idx := int(binary.LittleEndian.Uint32(m.excIdx[k*4 : k*4+4]))
			b := binary.LittleEndian.Uint64(m.excBits[k*8 : k*8+8])
			vals[idx] = math.Float64frombits(b)
		}
		if hasSel {
			for _, prU32 := range sel {
				pr := int(prU32)
				if pr >= ci.rows {
					return res, false, ErrBoundsExceeded
				}
				if !ci.isNull(pr) {
					res.addVal(vals[pr], 1, wantSum)
				}
			}
		} else if !ci.hasNulls {
			for _, v := range vals {
				res.addVal(v, 1, wantSum)
			}
		} else {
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
					res.addVal(vals[pos+bit], 1, wantSum)
					valid &= valid - 1
				}
				pos += take
			}
		}
		res.Unpacked = uint64(ci.rows)
		return res, true, nil

	default:
		return res, false, nil
	}
}
