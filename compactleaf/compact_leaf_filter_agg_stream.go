package compactleaf

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/columnbatch"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structural"
)

func prepareDictAggTable(st *compactstream.View, sp *LeafAggSpec, nonNull *[256]bool, vals *[256]int64) bool {
	for id := range st.DictCount() {
		entry, ok := st.DictionaryEntry(id)
		if !ok {
			return false
		}
		if bytes.Equal(entry, []byte("null")) {
			nonNull[id] = false
			continue
		}
		nonNull[id] = true
		switch sp.Op {
		case LeafAggCount:
		case LeafAggSumInt, LeafAggMinInt, LeafAggMaxInt:
			iv, ok := compactstream.CanonicalIntValue(entry)
			if !ok {
				return false
			}
			vals[id] = iv
		case LeafAggSumDecimal, LeafAggMinDecimal, LeafAggMaxDecimal:
			m, ok := parseDecimalAtScale(entry, sp.Scale)
			if !ok {
				return false
			}
			vals[id] = m
		default:
			return false
		}
	}
	return true
}

func aggGroupOnRange(st *compactstream.View,
	specs []LeafAggSpec,
	acc []LeafAggAcc,
	firstIdx int,
	groupMask uint32,
	base, count, surv int,
	fullLeaf bool,
	sc *LateMatScratch,
) bool {
	if count <= 0 {
		return true
	}
	// Single-spec shortcut when only one aggregate targets this column.
	if groupMask&(groupMask-1) == 0 {
		var mask leafSelMask
		if count <= 256 {
			mask.setAll(count)
			return aggOnChunk(st, &specs[firstIdx], base, count, &mask, surv, fullLeaf, &acc[firstIdx], sc)
		}
	}

	// Fast fused FOR SIMD path for any contiguous range (128, 256, 512, ... rows).
	if st.Kind() == compactstream.KindFOR && st.DictCount() == 0 && len(st.DictDir()) == 0 && len(st.DictData()) == 0 && st.ValidIntegerFORData() {
		allInt, needSum, _, _ := forGroupOps(specs, groupMask)
		if allInt && (st.Width() == 0 || st.Width() == 8 || st.Width() == 16 || st.Width() == 32) {
			fBase := int64(binary.LittleEndian.Uint64(st.Data()))
			var sumD, mnD, mxD uint64
			switch st.Width() {
			case 0:
			case 8:
				sumD, mnD, mxD = sumMinMaxPacked8SIMD(st.Data()[8+base:8+base+count], count)
			case 16:
				sumD, mnD, mxD = sumMinMaxPacked16SIMD(st.Data()[8+base*2:8+(base+count)*2], count)
			case 32:
				sumD, mnD, mxD = sumMinMaxPacked32SIMD(st.Data()[8+base*4:8+(base+count)*4], count)
			}
			return commitFORDeltaGroupAggs(specs, acc, groupMask, fBase, count, sumD, mnD, mxD, 0, needSum, true)
		}
	}

	// Full-range ALP DecimalFOR / DecimalDelta fused single-pass path.
	if st.Kind() == compactstream.KindStructural && structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()) == nil &&
		sc.colCache.Kind() == structural.StructuralALP {
		var mask leafSelMask
		if count <= 256 {
			mask.setAll(count)
			if alpAggDecimalGroupOnChunk(sc.colCache.ALP(), specs, acc, groupMask, base, count, &mask, count, true, sc) {
				return true
			}
		} else {
			for b := base; b < base+count; b += 256 {
				n := min(256, base+count-b)
				mask.setAll(n)
				if !alpAggDecimalGroupOnChunk(sc.colCache.ALP(), specs, acc, groupMask, b, n, &mask, n, true, sc) {
					goto fallbackChunks
				}
			}
			return true
		}
	}

fallbackChunks:
	// Process in 256-row chunks with fused per-column aggregation.
	for b := base; b < base+count; b += 256 {
		n := min(256, base+count-b)
		var mask leafSelMask
		mask.setAll(n)
		if !aggGroupOnChunk(st, specs, acc, firstIdx, groupMask, b, n, &mask, n, sc) {
			return false
		}
	}
	return true
}

func aggGroupOnChunk(st *compactstream.View,
	specs []LeafAggSpec,
	acc []LeafAggAcc,
	firstIdx int,
	groupMask uint32,
	base, chunkRows int,
	mask *leafSelMask,
	surv int,
	sc *LateMatScratch,
) bool {
	// Fused FOR masked integer group (single pass over surviving rows, zero per-row overflow checks for width<=32).
	if st.Kind() == compactstream.KindFOR && st.DictCount() == 0 && len(st.DictDir()) == 0 && len(st.DictData()) == 0 && st.ValidIntegerFORData() {
		allInt, needSum, _, _ := forGroupOps(specs, groupMask)
		if allInt && st.Width() < 64 {
			fBase := int64(binary.LittleEndian.Uint64(st.Data()))
			width := int(st.Width())
			packed := st.Data()[8:]
			if width == 0 {
				return commitFORDeltaGroupAggs(specs, acc, groupMask, fBase, surv, 0, 0, 0, 0, needSum, true)
			}
			safeSum := width <= 32
			var sumD uint64
			minD := uint64(math.MaxUint64)
			var maxD uint64
			var checkedSum int64
			hasVal := false
			aw := mask.activeWords()
			if width == 8 || width == 16 || width == 32 {
				for wi := range aw {
					w := mask.words[wi]
					off := base + wi*64
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						d := readPackedFORWord(packed, width, off+bit)
						sumD += d
						minD = min(minD, d)
						maxD = max(maxD, d)
					}
				}
				hasVal = surv > 0
			} else {
				for wi := range aw {
					w := mask.words[wi]
					off := base + wi*64
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						d := compactstream.ReadBits(packed, (off+bit)*width, width)
						if needSum {
							if safeSum {
								sumD += d
							} else {
								iv := int64(uint64(fBase) + d)
								if !hasVal {
									checkedSum = iv
								} else {
									var good bool
									checkedSum, good = checkedAddInt64(checkedSum, iv)
									if !good {
										return false
									}
								}
							}
						}
						minD = min(minD, d)
						maxD = max(maxD, d)
						hasVal = true
					}
				}
			}
			if !hasVal {
				return true
			}
			return commitFORDeltaGroupAggs(specs, acc, groupMask, fBase, surv, sumD, minD, maxD, checkedSum, needSum, safeSum)
		}
	}

	// Fused ALP1 DecimalFOR / DecimalDelta masked group (O(N) sequential delta walk, block unpack, advancing exc cursor).
	if st.Kind() == compactstream.KindStructural && structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()) == nil &&
		sc.colCache.Kind() == structural.StructuralALP {
		if alpAggDecimalGroupOnChunk(sc.colCache.ALP(), specs, acc, groupMask, base, chunkRows, mask, surv, surv == chunkRows, sc) {
			return true
		}
	}

	// Fused VCC1 CrossDelta / CrossFD group.
	if st.Kind() == compactstream.KindCrossDelta {
		if aggCrossDeltaGroupOnChunk(st, specs, acc, groupMask, base, chunkRows, mask, surv, sc) {
			return true
		}
	}
	if st.Kind() == compactstream.KindCrossFD {
		if aggCrossFDGroupOnChunk(st, specs, acc, groupMask, base, chunkRows, mask, surv, sc) {
			return true
		}
	}

	// Fallback: invoke single-agg path for each spec in groupMask.
	fullLeaf := base == 0 && chunkRows == st.Count() && surv == chunkRows
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		if !aggOnChunk(st, &specs[idx], base, chunkRows, mask, surv, fullLeaf, &acc[idx], sc) {
			return false
		}
	}
	return true
}

type alpDecimalGroupState struct {
	needSum, needMin, needMax bool
	targetScale               uint8
	rawSum, rawMin, rawMax    int64
	excSum, excMin, excMax    int64
	rawHas, excHas            bool
	excAt                     int
	nextExc                   uint32
}

func (s *alpDecimalGroupState) accum(sum, mn, mx *int64, has *bool, m int64) bool {
	if s.needSum {
		if !*has {
			*sum = m
		} else {
			v, good := checkedAddInt64(*sum, m)
			if !good {
				return false
			}
			*sum = v
		}
	}
	if s.needMin && (!*has || m < *mn) {
		*mn = m
	}
	if s.needMax && (!*has || m > *mx) {
		*mx = m
	}
	*has = true
	return true
}

func (s *alpDecimalGroupState) advanceExc(alpView *alp.ALPView) {
	s.excAt++
	if s.excAt < alpView.Exceptions() {
		s.nextExc = alpView.ExcPosAt(s.excAt)
	} else {
		s.nextExc = math.MaxUint32
	}
}

func (s *alpDecimalGroupState) processRowMaybeExc(alpView *alp.ALPView, sc *LateMatScratch, row uint32, val int64) bool {
	for s.nextExc < row {
		s.advanceExc(alpView)
	}
	if row == s.nextExc {
		raw, err := alpView.DecodeALPDecimalStringInto(sc.rawBuf[:0], int(row))
		if err != nil {
			return false
		}
		sc.rawBuf = raw
		m, good := parseDecimalAtScale(raw, s.targetScale)
		if !good || !s.accum(&s.excSum, &s.excMin, &s.excMax, &s.excHas, m) {
			return false
		}
		s.advanceExc(alpView)
		return true
	}
	return s.accum(&s.rawSum, &s.rawMin, &s.rawMax, &s.rawHas, val)
}

func (s *alpDecimalGroupState) mergeInto(specs []LeafAggSpec, acc []LeafAggAcc, groupMask uint32, surv int, factor int64) bool {
	var chunkSum, chunkMin, chunkMax int64
	chunkHas := false
	if s.rawHas {
		var good bool
		if s.needSum {
			if chunkSum, good = checkedScaleInt64(s.rawSum, factor); !good {
				return false
			}
		}
		if s.needMin {
			if chunkMin, good = checkedScaleInt64(s.rawMin, factor); !good {
				return false
			}
		}
		if s.needMax {
			if chunkMax, good = checkedScaleInt64(s.rawMax, factor); !good {
				return false
			}
		}
		chunkHas = true
	}
	if s.excHas {
		if !chunkHas {
			chunkSum, chunkMin, chunkMax, chunkHas = s.excSum, s.excMin, s.excMax, true
		} else {
			if s.needSum {
				v, good := checkedAddInt64(chunkSum, s.excSum)
				if !good {
					return false
				}
				chunkSum = v
			}
			if s.needMin && s.excMin < chunkMin {
				chunkMin = s.excMin
			}
			if s.needMax && s.excMax > chunkMax {
				chunkMax = s.excMax
			}
		}
	}
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		sp := &specs[idx]
		if sp.Op == LeafAggCount {
			acc[idx].Count += int64(surv)
			continue
		}
		acc[idx].Scale = s.targetScale
		if !chunkHas {
			continue
		}
		switch sp.Op {
		case LeafAggSumDecimal:
			if !acc[idx].HasValue {
				acc[idx].HasValue, acc[idx].IntVal = true, chunkSum
			} else {
				v, good := checkedAddInt64(acc[idx].IntVal, chunkSum)
				if !good {
					return false
				}
				acc[idx].IntVal = v
			}
		case LeafAggMinDecimal:
			if !acc[idx].HasValue || chunkMin < acc[idx].IntVal {
				acc[idx].HasValue, acc[idx].IntVal = true, chunkMin
			}
		case LeafAggMaxDecimal:
			if !acc[idx].HasValue || chunkMax > acc[idx].IntVal {
				acc[idx].HasValue, acc[idx].IntVal = true, chunkMax
			}
		}
	}
	return true
}

func alpSeekExcFrom(alpView *alp.ALPView, base int) (excAt int, nextExc uint32) {
	nextExc = math.MaxUint32
	if alpView.Exceptions() <= 0 {
		return 0, nextExc
	}
	lo, hi := 0, alpView.Exceptions()
	target := uint32(base)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if alpView.ExcPosAt(mid) < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < alpView.Exceptions() {
		nextExc = alpView.ExcPosAt(lo)
	}
	return lo, nextExc
}

func alpAggDecimalGroupOnChunk(alpView *alp.ALPView,
	specs []LeafAggSpec,
	acc []LeafAggAcc,
	groupMask uint32,
	base, chunkRows int,
	mask *leafSelMask,
	surv int,
	fullChunk bool,
	sc *LateMatScratch,
) bool {
	if (alpView.Mode() != alp.ALPModeDecimalFOR && alpView.Mode() != alp.ALPModeDecimalDelta) || surv == 0 {
		return surv == 0
	}
	var st alpDecimalGroupState
	scaleSet := false
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		sp := &specs[idx]
		switch sp.Op {
		case LeafAggCount:
			continue
		case LeafAggSumDecimal:
			st.needSum = true
		case LeafAggMinDecimal:
			st.needMin = true
		case LeafAggMaxDecimal:
			st.needMax = true
		default:
			return false
		}
		if !scaleSet {
			st.targetScale, scaleSet = sp.Scale, true
		} else if sp.Scale != st.targetScale {
			return false
		}
	}
	if !scaleSet {
		for gm := groupMask; gm != 0; {
			idx := bits.TrailingZeros32(gm)
			gm &= gm - 1
			acc[idx].Count += int64(surv)
		}
		return true
	}
	if alpView.Scale() > st.targetScale {
		return false
	}
	factor, ok := pow10Int64(int(st.targetScale - alpView.Scale()))
	if !ok {
		return false
	}
	st.excAt, st.nextExc = alpSeekExcFrom(alpView, base)
	var buf [264]int64
	w := int(alpView.Width())
	if alpView.Mode() == alp.ALPModeDecimalFOR {
		alignedStart := (base / 8) * 8
		skip := base - alignedStart
		total := skip + chunkRows
		if total > len(buf) {
			return false
		}
		at := (alignedStart / 8) * w
		bn := columnbatch.PackedByteLen(total, w)
		if at < 0 || bn < 0 || at+bn > len(alpView.Packed()) {
			return false
		}
		columnbatch.UnpackFORInt64(buf[:total], alpView.Packed()[at:at+bn], alpView.Base(), w)
		vals := buf[skip:total]
		noExc := st.nextExc >= uint32(base+chunkRows)
		if fullChunk && noExc {
			for i := range chunkRows {
				if !st.accum(&st.rawSum, &st.rawMin, &st.rawMax, &st.rawHas, vals[i]) {
					return false
				}
			}
		} else {
			aw := mask.activeWords()
			for wi := range aw {
				mw := mask.words[wi]
				off := wi * 64
				for mw != 0 {
					bit := bits.TrailingZeros64(mw)
					mw &= mw - 1
					local := off + bit
					if noExc {
						if !st.accum(&st.rawSum, &st.rawMin, &st.rawMax, &st.rawHas, vals[local]) {
							return false
						}
					} else if !st.processRowMaybeExc(alpView, sc, uint32(base+local), vals[local]) {
						return false
					}
				}
			}
		}
	} else {
		endRow := base + chunkRows
		running := alpView.Base()
		if base == 0 {
			if mask.hasBit(0) {
				if !st.processRowMaybeExc(alpView, sc, 0, running) {
					return false
				}
			} else if st.nextExc == 0 {
				st.advanceExc(alpView)
			}
		}
		for dStart := 0; dStart < base-1; dStart += len(buf) {
			n := min(len(buf), base-1-dStart)
			at := (dStart / 8) * w
			bn := columnbatch.PackedByteLen(n, w)
			if at < 0 || bn < 0 || at+bn > len(alpView.Packed()) {
				return false
			}
			columnbatch.UnpackFORInt64(buf[:n], alpView.Packed()[at:at+bn], alpView.DeltaBase(), w)
			for i := range n {
				running += buf[i]
			}
		}
		startDelta := max(base-1, 0)
		deltaCount := (endRow - 1) - startDelta
		if deltaCount > 0 {
			alignedStart := (startDelta / 8) * 8
			skip := startDelta - alignedStart
			total := skip + deltaCount
			if total > len(buf) {
				return false
			}
			at := (alignedStart / 8) * w
			bn := columnbatch.PackedByteLen(total, w)
			if at < 0 || bn < 0 || at+bn > len(alpView.Packed()) {
				return false
			}
			columnbatch.UnpackFORInt64(buf[:total], alpView.Packed()[at:at+bn], alpView.DeltaBase(), w)
			deltas := buf[skip:total]
			noExc := st.nextExc >= uint32(endRow)
			for i := range deltaCount {
				running += deltas[i]
				row := startDelta + i + 1
				if !fullChunk && !mask.hasBit(row-base) {
					continue
				}
				if noExc {
					if !st.accum(&st.rawSum, &st.rawMin, &st.rawMax, &st.rawHas, running) {
						return false
					}
				} else if !st.processRowMaybeExc(alpView, sc, uint32(row), running) {
					return false
				}
			}
		}
	}
	return st.mergeInto(specs, acc, groupMask, surv, factor)
}

func dict2NullFlags(st *compactstream.View) (n0, n1, ok bool) {
	e0, ok0 := st.DictionaryEntry(0)
	e1, ok1 := st.DictionaryEntry(1)
	if !ok0 || !ok1 {
		return false, false, false
	}
	return bytes.Equal(e0, []byte("null")), bytes.Equal(e1, []byte("null")), true
}

func aggOnChunk(st *compactstream.View,
	sp *LeafAggSpec,
	base, chunkRows int,
	mask *leafSelMask,
	surv int,
	fullLeaf bool,
	acc *LeafAggAcc,
	sc *LateMatScratch,
) bool {
	// O(1) full-leaf shortcuts using compressed stream metadata.
	if fullLeaf {
		switch st.Kind() {
		case compactstream.KindPrefixInt:
			if first, step, ok := st.BarePrefixIntegerArithmetic(); ok {
				n := int64(st.Count())
				switch sp.Op {
				case LeafAggCount:
					acc.Count += n
					return true
				case LeafAggMinInt, LeafAggMaxInt:
					if mn, mx, found, sup := st.CountIntegerExtrema(); sup && found {
						if sp.Op == LeafAggMinInt {
							return acc.addInt(mn, sp.Op)
						}
						return acc.addInt(mx, sp.Op)
					}
				case LeafAggSumInt:
					if sum, ok := closedFormLinearSum(first, step, n); ok {
						return acc.addInt(sum, sp.Op)
					}
					return false
				}
			}
		case compactstream.KindFOR:
			if st.DictCount() == 0 && len(st.DictDir()) == 0 && len(st.DictData()) == 0 && st.ValidIntegerFORData() {
				switch sp.Op {
				case LeafAggCount:
					acc.Count += int64(st.Count())
					return true
				case LeafAggMinInt, LeafAggMaxInt:
					if mn, mx, found, sup := st.CountIntegerExtrema(); sup && found {
						if sp.Op == LeafAggMinInt {
							return acc.addInt(mn, sp.Op)
						}
						return acc.addInt(mx, sp.Op)
					}
				case LeafAggSumInt:
					if st.Width() == 8 || st.Width() == 16 || st.Width() == 32 {
						fBase := int64(binary.LittleEndian.Uint64(st.Data()))
						var sumD uint64
						switch st.Width() {
						case 8:
							sumD, _, _ = sumMinMaxPacked8SIMD(st.Data()[8:], st.Count())
						case 16:
							sumD, _, _ = sumMinMaxPacked16SIMD(st.Data()[8:], st.Count())
						case 32:
							sumD, _, _ = sumMinMaxPacked32SIMD(st.Data()[8:], st.Count())
						}
						if sumD > math.MaxInt64 {
							return false
						}
						cur := int64(0)
						if acc.HasValue {
							cur = acc.IntVal
						}
						baseTotal, ok := checkedMulAddInt64(cur, fBase, st.Count())
						if !ok {
							return false
						}
						total, ok := checkedAddInt64(baseTotal, int64(sumD))
						if !ok {
							return false
						}
						acc.HasValue = true
						acc.IntVal = total
						return true
					}
				}
			}
		case compactstream.KindDictionary:
			if sp.Op == LeafAggCount && st.Width() == 1 && st.DictCount() == 2 {
				if n0, n1, ok := dict2NullFlags(st); ok {
					switch {
					case !n0 && !n1:
						acc.Count += int64(st.Count())
					case n0 && n1:
					default:
						ones := int64(popcountBytesMasked(st.Data(), st.Count()))
						if n0 {
							acc.Count += ones
						} else {
							acc.Count += int64(st.Count()) - ones
						}
					}
					return true
				}
			}
		case compactstream.KindStructural:
			if structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()) == nil && sc.colCache.Kind() == structural.StructuralALP {
				alpView := sc.colCache.ALP()
				if (alpView.Mode() == alp.ALPModeDecimalFOR || alpView.Mode() == alp.ALPModeDecimalDelta) && alpView.Exceptions() == 0 && alpView.Scale() <= sp.Scale {
					switch sp.Op {
					case LeafAggCount:
						acc.Count += int64(alpView.Rows())
						return true
					case LeafAggMinDecimal, LeafAggMaxDecimal:
						factor, ok := pow10Int64(int(sp.Scale - alpView.Scale()))
						if ok {
							val := alpView.MinVal()
							if sp.Op == LeafAggMaxDecimal {
								val = alpView.MaxVal()
							}
							if scaled, ok := checkedScaleInt64(val, factor); ok {
								acc.Scale = sp.Scale
								return acc.addInt(scaled, sp.Op)
							}
						}
						return false
					}
				}
			}
		}
	}

	// Fast integer streams (FOR / Delta / DeltaPack / bare PrefixInt / RankAffine).
	if sp.Op == LeafAggCount || sp.Op == LeafAggSumInt || sp.Op == LeafAggMinInt || sp.Op == LeafAggMaxInt {
		switch st.Kind() {
		case compactstream.KindFOR:
			if st.DictCount() == 0 && len(st.DictDir()) == 0 && len(st.DictData()) == 0 && st.ValidIntegerFORData() {
				if sp.Op == LeafAggCount {
					acc.Count += int64(surv)
					return true
				}
				fBase := int64(binary.LittleEndian.Uint64(st.Data()))
				width := int(st.Width())
				packed := st.Data()[8:]
				aw := mask.activeWords()
				for wi := range aw {
					w := mask.words[wi]
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						local := wi*64 + bit
						var iv int64
						if width == 0 {
							iv = fBase
						} else {
							iv = int64(uint64(fBase) + compactstream.ReadBits(packed, (base+local)*width, width))
						}
						if !acc.addInt(iv, sp.Op) {
							return false
						}
					}
				}
				return true
			}
		case compactstream.KindDelta, compactstream.KindDeltaPack, compactstream.KindPrefixInt, compactstream.KindRankAffine:
			bare := st.Kind() == compactstream.KindDelta || st.Kind() == compactstream.KindDeltaPack ||
				(len(st.Data()) >= 2 && st.Data()[0]&1 == 0 && st.DictCount() == 2 && len(st.DictDir()) == 4 &&
					binary.LittleEndian.Uint32(st.DictDir()) == 0 && len(st.DictData()) == 0)
			if bare {
				if sp.Op == LeafAggCount {
					acc.Count += int64(surv)
					return true
				}
				aw := mask.activeWords()
				for wi := range aw {
					w := mask.words[wi]
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						local := wi*64 + bit
						iv, ok := integerValue(st, base+local)
						if !ok || !acc.addInt(iv, sp.Op) {
							return false
						}
					}
				}
				return true
			}
		}
	}

	// Fast ALP1 exact decimal stream (FOR & Delta, block unpack, advancing exc cursor).
	if (sp.Op == LeafAggCount || sp.Op == LeafAggSumDecimal || sp.Op == LeafAggMinDecimal || sp.Op == LeafAggMaxDecimal) &&
		st.Kind() == compactstream.KindStructural && structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()) == nil &&
		sc.colCache.Kind() == structural.StructuralALP {
		alpView := sc.colCache.ALP()
		if sp.Op == LeafAggCount {
			acc.Count += int64(surv)
			return true
		}
		// Find slot index inside specs? Use single-element local slice wrapper.
		oneSpec := [1]LeafAggSpec{*sp}
		oneAcc := [1]LeafAggAcc{*acc}
		if alpAggDecimalGroupOnChunk(alpView, oneSpec[:], oneAcc[:], 1, base, chunkRows, mask, surv, surv == chunkRows, sc) {
			*acc = oneAcc[0]
			return true
		}
	}

	// Fast 1-bit dictionary COUNT via word-wide POPCNT (zero row-by-row bit extraction!).
	if sp.Op == LeafAggCount && st.Kind() == compactstream.KindDictionary && st.Width() == 1 && st.DictCount() == 2 && (base&63) == 0 {
		if n0, n1, ok := dict2NullFlags(st); ok {
			switch {
			case !n0 && !n1:
				acc.Count += int64(surv)
			case n0 && n1:
			default:
				aw := mask.activeWords()
				baseByte := base >> 3
				for wi := range aw {
					w := mask.words[wi]
					if w == 0 {
						continue
					}
					off := baseByte + wi*8
					var dw uint64
					if off+8 <= len(st.Data()) {
						dw = binary.LittleEndian.Uint64(st.Data()[off : off+8])
					} else {
						for b := 0; off+b < len(st.Data()) && b < 8; b++ {
							dw |= uint64(st.Data()[off+b]) << uint(b*8)
						}
					}
					if !n0 {
						dw = ^dw
					}
					acc.Count += int64(bits.OnesCount64(w & dw))
				}
			}
			return true
		}
	}

	// Fast dictionary stream: pre-parse <=256 dictionary entries once per chunk.
	if st.Kind() == compactstream.KindDictionary && st.DictCount() <= 256 {
		var isNonNull [256]bool
		var vals [256]int64
		if !prepareDictAggTable(st, sp, &isNonNull, &vals) {
			return false
		}
		if sp.Op == LeafAggSumDecimal || sp.Op == LeafAggMinDecimal || sp.Op == LeafAggMaxDecimal {
			acc.Scale = sp.Scale
		}
		aw := mask.activeWords()
		for wi := range aw {
			w := mask.words[wi]
			for w != 0 {
				bit := bits.TrailingZeros64(w)
				w &= w - 1
				local := wi*64 + bit
				id := int(compactstream.ReadBits(st.Data(), (base+local)*int(st.Width()), int(st.Width())))
				if id < 0 || id >= st.DictCount() || id >= len(isNonNull) {
					return false
				}
				if !isNonNull[id] {
					continue
				}
				if sp.Op == LeafAggCount {
					acc.Count++
				} else if !acc.addInt(vals[id], sp.Op) {
					return false
				}
			}
		}
		return true
	}

	// Generic masked stream row fallback.
	aw := mask.activeWords()
	for wi := range aw {
		w := mask.words[wi]
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			row := base + wi*64 + bit
			if !aggRow(st, sp, row, acc, sc) {
				return false
			}
		}
	}
	return true
}

func aggRow(st *compactstream.View, sp *LeafAggSpec, row int, acc *LeafAggAcc, sc *LateMatScratch) bool {
	if st.Kind() == compactstream.KindCrossDelta || st.Kind() == compactstream.KindCrossFD {
		return aggVCC1Row(st, sp, row, acc, sc)
	}
	if sp.Op == LeafAggSumInt || sp.Op == LeafAggMinInt || sp.Op == LeafAggMaxInt {
		if iv, ok := integerValue(st, row); ok {
			return acc.addInt(iv, sp.Op)
		}
	}
	raw, ok := st.AppendValue(sc.rawBuf[:0], row)
	if !ok {
		return false
	}
	sc.rawBuf = raw
	return sp.aggregateRaw(raw, acc)
}
