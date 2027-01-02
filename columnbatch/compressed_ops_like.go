package columnbatch

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"unicode/utf8"

	"github.com/thesyncim/vibejson/x/byteview"
)

// MatchEncodedTextLike evaluates SQL LIKE ('%', '_', and '\' escapes) directly
// on EncDict, EncConst, EncRLE, EncFSST (with inline 256-bit trigram mini-block
// blooms and compressed-domain symbol DFA), and EncTemplate columns. Fails safe
// (handled=false) on non-ASCII Unicode case-folding edge cases.
func MatchEncodedTextLike(
	stripe []byte,
	colIdx int,
	pattern string,
	caseInsensitive bool,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	return MatchEncodedTextLikeRange(stripe, colIdx, pattern, caseInsensitive, 0, MaxWideStripeRows, dst, sc)
}

// MatchEncodedTextLikeRange evaluates SQL LIKE / ILIKE against ONLY rows in
// [rowLo, rowHi) of an EncDict, EncConst, EncRLE, EncFSST, or EncTemplate column.
// On EncFSST it skips all 64-row mini-blocks outside [rowLo, rowHi), and on
// EncTemplate it skips decoding/matching rows outside [rowLo, rowHi).
func MatchEncodedTextLikeRange(
	stripe []byte,
	colIdx int,
	pattern string,
	caseInsensitive bool,
	rowLo, rowHi int,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	dst = dst[:0]
	if caseInsensitive && !isASCIIString(pattern) {
		return dst, false, nil
	}
	ci, err := locateStripeCol(stripe, colIdx)
	if err != nil {
		return dst, false, err
	}
	return ci.matchTextLikeRange(pattern, caseInsensitive, rowLo, rowHi, dst, sc)
}

func (ci *stripeColInfo) matchTextLikeRange(pattern string, caseInsensitive bool, rowLo, rowHi int, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	if ci.colType != TypeBytes {
		return dst, false, nil
	}
	rowLo = max(rowLo, 0)
	rowHi = min(rowHi, ci.rows)
	if ci.rows == 0 || rowLo >= rowHi || ci.allNull || ci.enc == EncAllNull {
		return dst, true, nil
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	return ci.matchBytesPayloadLikeRange(pattern, caseInsensitive, rowLo, rowHi, dst, sc)
}

func (td *tplDef) canSkipByLit(litBytes []byte, pattern string, caseInsensitive bool, sc *CompressedOpScratch) (foundStatic, canSkip bool) {
	for p := 0; p <= td.numSlots; p++ {
		if bytesContainsFold(td.parts[p], litBytes, caseInsensitive) {
			return true, false
		}
	}
	if !td.litContainedInSingleSlot(litBytes, caseInsensitive) {
		return false, false
	}
	for s := 0; s < td.numSlots; s++ {
		sm := &td.slots[s]
		if sm.colType == TypeInt64 {
			if isAllASCIIDigits(litBytes) {
				return false, false
			}
			continue
		}
		if sc.tplBytesSlotCanMatchSubstring(sm.enc, sm.data, td.rows, litBytes, pattern, caseInsensitive) {
			return false, false
		}
	}
	return false, true
}

func (ci *stripeColInfo) matchBytesLikeRangeSimple(pattern string, caseInsensitive bool, rowLo, rowHi int, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	data, rows := ci.data, ci.rows
	switch ci.enc {
	case EncConst:
		val, err := parseConstBytes(data, false)
		if err != nil {
			return dst, false, err
		}
		if caseInsensitive && !isASCIIBytes(val) {
			return dst, false, nil
		}
		if matchLikeBytes(val, pattern, caseInsensitive) {
			return ci.emitNonNullRange(rowLo, rowHi, dst), true, nil
		}
		return dst, true, nil

	case EncRLE:
		dc, lens, arena, offs, runs, rData, err := parseRLEBytesMeta(data, rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return dst, false, err
		}
		words := NullWords(dc)
		clear(sc.matchBits[:words])
		matchCount := 0
		for d := 0; d < dc; d++ {
			entry := rleBytesEntryAt(lens, arena, offs, d)
			if caseInsensitive && !isASCIIBytes(entry) {
				return dst, false, nil
			}
			if matchLikeBytes(entry, pattern, caseInsensitive) {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchCount++
			}
		}
		if matchCount == 0 {
			return dst, true, nil
		}
		if matchCount == dc {
			return ci.emitNonNullRange(rowLo, rowHi, dst), true, nil
		}
		row := 0
		off := 0
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(rData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(rData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > rows || code >= uint32(dc) {
				return dst, false, ErrCorruptStream
			}
			runEnd := row + runLen
			if runEnd > rowLo && row < rowHi && (sc.matchBits[code>>6]>>(code&63))&1 != 0 {
				lo := max(row, rowLo)
				hi := min(runEnd, rowHi)
				dst = ci.emitNonNullRange(lo, hi, dst)
			}
			row = runEnd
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
		subLit, isPureSub := asPureSubstringPattern(pattern)
		var subLitBytes []byte
		if isPureSub {
			subLitBytes = byteview.Bytes(subLit)
			if len(subLitBytes) == 0 {
				return ci.emitNonNullRange(rowLo, rowHi, dst), true, nil
			}
		}
		words := NullWords(v.dictCount)
		clear(sc.matchBits[:words])
		matchCount := 0
		minMatch, maxMatch := v.dictCount, -1
		longLit, hasLongLit := "", false
		if !isPureSub {
			longLit, hasLongLit = longestUnescapedLiteralRun(pattern)
		}
		for d := 0; d < v.dictCount; d++ {
			entry := v.entryAt(d)
			if caseInsensitive && !isASCIIBytes(entry) {
				return dst, false, nil
			}
			var matched bool
			if isPureSub {
				matched = bytesContainsFold(entry, subLitBytes, caseInsensitive)
			} else if hasLongLit && !bytesContainsFoldString(entry, longLit, caseInsensitive) {
				matched = false
			} else {
				matched = matchLikeBytes(entry, pattern, caseInsensitive)
			}
			if matched {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchCount++
				if d < minMatch {
					minMatch = d
				}
				maxMatch = d
			}
		}
		if matchCount == 0 {
			return dst, true, nil
		}
		if matchCount == v.dictCount {
			return ci.emitNonNullRange(rowLo, rowHi, dst), true, nil
		}
		if rowLo == 0 && rowHi == rows {
			maxValid := uint32(v.dictCount - 1)
			if matchCount == maxMatch-minMatch+1 {
				if swarDst, handled, err := ci.swarFilterPacked(v.packed, rows, v.bw, uint32(minMatch), uint32(maxMatch), maxValid, dst); handled {
					return swarDst, true, err
				}
			}
			if swarDst, handled, err := ci.swarFilterPackedBitset(v.packed, rows, v.bw, sc.matchBits[:words], maxValid, dst); handled {
				return swarDst, true, err
			}
		}
		if (rowHi-rowLo)*4 <= rows {
			for i := rowLo; i < rowHi; i++ {
				if ci.isNull(i) {
					continue
				}
				c := uint32(unpackBitWidthAt(v.packed, i, v.bw))
				if c >= uint32(v.dictCount) {
					return dst, false, ErrCorruptStream
				}
				if (sc.matchBits[c>>6]>>(c&63))&1 != 0 {
					dst = append(dst, uint32(i))
				}
			}
			return dst, true, nil
		}
		codes := sc.ensureU32(rows)
		unpackUint32(codes, v.packed, v.bw)
		dst, err = ci.filterCodesBitsetU32(codes, rowLo, rowHi, v.dictCount, sc.matchBits[:words], dst)
		return dst, true, err

	default:
		return dst, false, nil
	}
}

func (ci *stripeColInfo) matchBytesPayloadLikeRange(pattern string, caseInsensitive bool, rowLo, rowHi int, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	switch ci.enc {
	case EncConst, EncRLE, EncDict:
		return ci.matchBytesLikeRangeSimple(pattern, caseInsensitive, rowLo, rowHi, dst, sc)

	case EncFSST:
		return ci.matchFSSTLikeRange(pattern, caseInsensitive, rowLo, rowHi, dst, sc)
	case EncTemplate:
		return ci.matchTemplateLikeRange(pattern, caseInsensitive, rowLo, rowHi, dst, sc)
	default:
		return dst, false, nil
	}
}

func (ci *stripeColInfo) matchTemplateLikeRange(pattern string, caseInsensitive bool, rowLo, rowHi int, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	data, rows := ci.data, ci.rows
	v, err := parseTemplateMeta(data, rows, ci.nonNullInRange(0, rows))
	if err != nil {
		return dst, false, err
	}

	const (
		tplSkip   uint8 = 0
		tplHitAll uint8 = 1
		tplCheck  uint8 = 2
		tplPlan   uint8 = 3 // zero-rebuild slot predicate plan
	)
	type tplLikePlanKind uint8
	const (
		planInt64Ranges tplLikePlanKind = iota + 1 // slot[slotIdx] matches any of i64Ranges[:nRanges]
		planInt64EqTail                            // slot[slotIdx] == eqVal; remaining rows checked via full LIKE
		planBytesPrefix                            // slot[0] EncDict/EncConst/EncRLE HasPrefix(rem)
	)
	type tplLikePlan struct {
		kind      tplLikePlanKind
		slotIdx   int
		nRanges   int
		i64Ranges [19]i64Range
		eqVal     int64
		rem       []byte
	}
	var tplState [tplMaxTemplates]uint8
	var tplPlans [tplMaxTemplates]tplLikePlan

	for t := 0; t < v.numTemplates; t++ {
		td := &v.tpls[t]
		if lit, ok := asPureSubstringPattern(pattern); ok {
			litBytes := byteview.Bytes(lit)
			if len(litBytes) == 0 {
				tplState[t] = tplHitAll
				continue
			}
			foundStatic, canSkip := td.canSkipByLit(litBytes, pattern, caseInsensitive, sc)
			if foundStatic {
				tplState[t] = tplHitAll
				continue
			}
			if canSkip {
				tplState[t] = tplSkip
				continue
			}
			if !caseInsensitive {
				if slotIdx, ranges, nRanges, matched, impossible := td.planSubstrInt64(litBytes, pattern, sc); impossible {
					tplState[t] = tplSkip
					continue
				} else if matched {
					tplState[t] = tplPlan
					tplPlans[t] = tplLikePlan{
						kind:      planInt64Ranges,
						slotIdx:   slotIdx,
						nRanges:   nRanges,
						i64Ranges: ranges,
					}
					continue
				}
			}
		} else if longLit, hasLongLit := longestUnescapedLiteralRun(pattern); hasLongLit {
			// Necessary-condition pruning for general LIKE patterns containing '_'.
			if _, canSkip := td.canSkipByLit(byteview.Bytes(longLit), pattern, caseInsensitive, sc); canSkip {
				tplState[t] = tplSkip
				continue
			}
		}
		if lit, ok := asPurePrefixPattern(pattern); ok {
			litBytes := byteview.Bytes(lit)
			rem := litBytes
			s := 0
			resolved := false
			for {
				p := td.parts[s]
				if len(rem) <= len(p) {
					if bytesHasPrefixFold(p, rem, caseInsensitive) {
						tplState[t] = tplHitAll
					} else {
						tplState[t] = tplSkip
					}
					resolved = true
					break
				}
				if !bytesHasPrefixFold(rem, p, caseInsensitive) {
					tplState[t] = tplSkip
					resolved = true
					break
				}
				rem = rem[len(p):]
				if s >= td.numSlots {
					tplState[t] = tplSkip
					resolved = true
					break
				}
				if caseInsensitive {
					break
				}
				sm := &td.slots[s]
				if sm.colType == TypeBytes && sm.enc == EncConst {
					cv, cerr := parseConstBytes(sm.data, false)
					if cerr != nil {
						return dst, false, cerr
					}
					if len(rem) <= len(cv) {
						if bytes.HasPrefix(cv, rem) {
							tplState[t] = tplHitAll
						} else {
							tplState[t] = tplSkip
						}
						resolved = true
						break
					}
					if !bytes.HasPrefix(rem, cv) {
						tplState[t] = tplSkip
						resolved = true
						break
					}
					rem = rem[len(cv):]
					s++
					continue
				}
				if sm.colType == TypeInt64 && (s+1 == td.numSlots || (len(td.parts[s+1]) > 0 && !isASCIIDigit(td.parts[s+1][0]))) {
					dEnd := 0
					for dEnd < len(rem) && isASCIIDigit(rem[dEnd]) {
						dEnd++
					}
					if dEnd == 0 {
						tplState[t] = tplSkip
						resolved = true
						break
					}
					if dEnd == len(rem) {
						ranges, nRanges := int64PrefixRanges(rem)
						if nRanges == 0 {
							tplState[t] = tplSkip
						} else {
							tplState[t] = tplPlan
							tplPlans[t] = tplLikePlan{
								kind:      planInt64Ranges,
								slotIdx:   s,
								nRanges:   nRanges,
								i64Ranges: ranges,
							}
						}
						resolved = true
						break
					}
					ev, ok := isCanonicalNonNegInt64(rem[:dEnd])
					if !ok {
						tplState[t] = tplSkip
						resolved = true
						break
					}
					tail := rem[dEnd:]
					if len(tail) <= len(td.parts[s+1]) {
						if !bytes.HasPrefix(td.parts[s+1], tail) {
							tplState[t] = tplSkip
						} else {
							var r [19]i64Range
							r[0] = i64Range{lo: ev, hi: ev}
							tplState[t] = tplPlan
							tplPlans[t] = tplLikePlan{
								kind:      planInt64Ranges,
								slotIdx:   s,
								nRanges:   1,
								i64Ranges: r,
							}
						}
						resolved = true
						break
					}
					if !bytes.HasPrefix(tail, td.parts[s+1]) {
						tplState[t] = tplSkip
					} else {
						tplState[t] = tplPlan
						tplPlans[t] = tplLikePlan{
							kind:    planInt64EqTail,
							slotIdx: s,
							eqVal:   ev,
						}
					}
					resolved = true
					break
				}
				if sm.colType == TypeBytes {
					encS := sm.enc
					if encS == EncDict || encS == EncConst || encS == EncRLE || encS == EncRaw {
						tplState[t] = tplPlan
						tplPlans[t] = tplLikePlan{
							kind:    planBytesPrefix,
							slotIdx: s,
							rem:     rem,
						}
						resolved = true
					}
				}
				break
			}
			if resolved {
				continue
			}
		}
		tplState[t] = tplCheck
	}

	needDecode := v.residualRows > 0
	allHit := v.residualRows == 0
	allSkip := v.residualRows == 0
	for t := 0; t < v.numTemplates; t++ {
		switch tplState[t] {
		case tplCheck, tplPlan:
			needDecode = true
			allHit = false
			allSkip = false
		case tplHitAll:
			allSkip = false
		case tplSkip:
			allHit = false
		}
	}
	// Fast path: every template statically skips and no residual rows -> skip unpacking ids!
	if allSkip {
		return dst, true, nil
	}
	// Fast path: every template statically hits and no residual rows -> skip unpacking ids!
	if allHit {
		return ci.emitNonNullRange(rowLo, rowHi, dst), true, nil
	}

	// Reserve the start of sc.u32 for nested filters on residual or plan slots.
	offset := 0
	if v.resEnc == EncDict || v.resEnc == EncTemplate {
		offset = max(offset, v.residualRows)
	}
	for t := range v.numTemplates {
		if tplState[t] == tplPlan {
			offset = max(offset, v.tpls[t].rows)
		}
	}
	ids := sc.ensureU32(offset + rows)[offset:]
	unpackUint32(ids, v.idsPacked, v.idBW)

	if !needDecode {
		for i := rowLo; i < rowHi; i++ {
			if ci.isNull(i) {
				continue
			}
			id := int(ids[i])
			if id < v.numTemplates && tplState[id] == tplHitAll {
				dst = append(dst, uint32(i))
			}
		}
		return dst, true, nil
	}

	var tplStart [tplMaxTemplates]int
	var tplCount [tplMaxTemplates]int
	resStart, resCount := 0, 0
	for i := 0; i < rowLo; i++ {
		if ci.isNull(i) {
			continue
		}
		id := int(ids[i])
		if id < v.numTemplates {
			tplStart[id]++
		} else if id == v.numTemplates {
			resStart++
		}
	}
	for i := rowLo; i < rowHi; i++ {
		if ci.isNull(i) {
			continue
		}
		id := int(ids[i])
		if id < v.numTemplates {
			tplCount[id]++
		} else if id == v.numTemplates {
			resCount++
		}
	}

	// Allocate single sc.tplMatches buffer for all tplPlan + residual hit flags.
	var planHits [tplMaxTemplates][]bool
	var resHit []bool
	totalPlanHits := 0
	for t := range v.numTemplates {
		if tplStart[t]+tplCount[t] > v.tpls[t].rows {
			return dst, false, ErrCorruptStream
		}
		if tplState[t] == tplPlan && tplCount[t] > 0 {
			totalPlanHits += tplCount[t]
		}
	}
	if resStart+resCount > v.residualRows {
		return dst, false, ErrCorruptStream
	}
	totalHitBuf := totalPlanHits + resCount
	if totalHitBuf > 0 {
		sc.tplMatches = growScratch(sc.tplMatches, totalHitBuf)
		clear(sc.tplMatches)
	}
	hitPos := 0
	for t := range v.numTemplates {
		if tplState[t] == tplPlan && tplCount[t] > 0 {
			planHits[t] = sc.tplMatches[hitPos : hitPos+tplCount[t]]
			hitPos += tplCount[t]
		}
	}
	if v.residualRows > 0 && resCount > 0 {
		resHit = sc.tplMatches[hitPos : hitPos+resCount]
	}

	// Execute zero-rebuild plans before decoding any tplCheck slots.
	for t := range v.numTemplates {
		if tplState[t] != tplPlan || tplCount[t] == 0 {
			continue
		}
		td := &v.tpls[t]
		pl := &tplPlans[t]
		hits := planHits[t]
		lo, hi := tplStart[t], tplStart[t]+tplCount[t]
		switch pl.kind {
		case planInt64Ranges:
			slot := td.slots[pl.slotIdx]
			if pl.nRanges == 1 {
				slotCI := stripeColInfo{rows: td.rows, colType: TypeInt64, enc: slot.enc, data: slot.data}
				subDst, ok, err := slotCI.filterInt64Range(pl.i64Ranges[0].lo, pl.i64Ranges[0].hi, true, true, sc.u32b[:0], sc)
				sc.u32b = subDst
				if err != nil {
					return dst, false, err
				}
				if ok {
					for _, r := range subDst {
						ri := int(r)
						if ri >= lo && ri < hi {
							hits[ri-lo] = true
						}
					}
					continue
				}
			}
			vals, err := sc.decodeTplInt64Slot(slot, td.rows)
			if err != nil {
				return dst, false, err
			}
			ranges := pl.i64Ranges[:pl.nRanges]
			for ri := lo; ri < hi; ri++ {
				if inI64Ranges(vals[ri], ranges) {
					hits[ri-lo] = true
				}
			}

		case planInt64EqTail:
			slot := td.slots[pl.slotIdx]
			slotCI := stripeColInfo{rows: td.rows, colType: TypeInt64, enc: slot.enc, data: slot.data}
			subDst, ok, err := slotCI.filterInt64Range(pl.eqVal, pl.eqVal, true, true, sc.u32b[:0], sc)
			sc.u32b = subDst
			if err != nil {
				return dst, false, err
			}
			anyCandidate := false
			if ok {
				for _, r := range subDst {
					ri := int(r)
					if ri >= lo && ri < hi {
						hits[ri-lo] = true
						anyCandidate = true
					}
				}
			} else {
				vals, derr := sc.decodeTplInt64Slot(slot, td.rows)
				if derr != nil {
					return dst, false, derr
				}
				for ri := lo; ri < hi; ri++ {
					if vals[ri] == pl.eqVal {
						hits[ri-lo] = true
						anyCandidate = true
					}
				}
			}
			if anyCandidate {
				// Decode slots and verify full LIKE only on the narrowed candidate rows!
				sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, td.numSlots)
				cols := sc.wideBatch.Cols[:td.numSlots]
				if err := td.decodeSlots(&sc.wideBatch, cols); err != nil {
					return dst, false, err
				}
				for ri := lo; ri < hi; ri++ {
					if !hits[ri-lo] {
						continue
					}
					rowBuf := td.buildRow(sc.tmpBytes, cols, ri)
					sc.tmpBytes = rowBuf
					if !matchLikeBytes(rowBuf, pattern, false) {
						hits[ri-lo] = false
					}
				}
			}

		case planBytesPrefix:
			ambiguous, err := sc.evalTplBytesSlotPrefix(td, pl.slotIdx, pl.rem, lo, hi, hits)
			if err != nil {
				return dst, false, err
			}
			if ambiguous {
				// Fall back cleanly to full row check for this template.
				tplState[t] = tplCheck
			}
		}
	}

	// Only materialize slots needed for tplCheck templates in this range.
	nSlots := 0
	for t := range v.numTemplates {
		if tplState[t] == tplCheck && tplCount[t] > 0 {
			nSlots += v.tpls[t].numSlots
		}
	}
	sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, nSlots)
	cols := sc.wideBatch.Cols
	var tplCols [tplMaxTemplates][]Column
	for t := range v.numTemplates {
		if tplState[t] != tplCheck || tplCount[t] == 0 {
			continue
		}
		td := &v.tpls[t]
		tplCols[t], cols = cols[:td.numSlots], cols[td.numSlots:]
		if err := td.decodeSlots(&sc.wideBatch, tplCols[t]); err != nil {
			return dst, false, err
		}
	}

	if v.residualRows > 0 && resCount > 0 {
		residual := stripeColInfo{enc: v.resEnc, data: v.resData, rows: v.residualRows}
		subDst, ok, err := residual.matchBytesPayloadLikeRange(pattern, caseInsensitive, resStart, resStart+resCount, sc.u32b[:0], sc)
		sc.u32b = subDst
		if err != nil {
			return dst, false, err
		}
		if ok {
			for _, idx := range subDst {
				resHit[int(idx)-resStart] = true
			}
		} else {
			rc := &sc.wideCol
			rc.Reset()
			rc.Type = TypeBytes
			rc.Rows = v.residualRows
			if err := sc.wideBatch.decodeColumn(rc, v.resEnc, colFlagAllValid, v.residualRows, v.resData); err != nil {
				return dst, false, err
			}
			for k := 0; k < resCount; k++ {
				rb := rc.Bytes(resStart + k)
				if caseInsensitive && !isASCIIBytes(rb) {
					return dst, false, nil
				}
				if matchLikeBytes(rb, pattern, caseInsensitive) {
					resHit[k] = true
				}
			}
		}
	}

	var cur [tplMaxTemplates]int
	copy(cur[:], tplStart[:])
	resCur := 0
	var numBuf [24]byte
	for i := rowLo; i < rowHi; i++ {
		if ci.isNull(i) {
			continue
		}
		id := int(ids[i])
		if id < v.numTemplates {
			idx := cur[id]
			cur[id]++
			switch tplState[id] {
			case tplSkip:
				continue
			case tplHitAll:
				dst = append(dst, uint32(i))
			case tplPlan:
				if planHits[id][idx-tplStart[id]] {
					dst = append(dst, uint32(i))
				}
			case tplCheck:
				td := &v.tpls[id]
				rowBuf := sc.tmpBytes[:0]
				for s := 0; s < td.numSlots; s++ {
					rowBuf = append(rowBuf, td.parts[s]...)
					if td.slots[s].colType == TypeInt64 {
						rowBuf = append(rowBuf, strconv.AppendInt(numBuf[:0], tplCols[id][s].I64[idx], 10)...)
					} else {
						rowBuf = append(rowBuf, tplCols[id][s].Bytes(idx)...)
					}
				}
				rowBuf = append(rowBuf, td.parts[td.numSlots]...)
				sc.tmpBytes = rowBuf
				if caseInsensitive && !isASCIIBytes(rowBuf) {
					return dst, false, nil
				}
				if matchLikeBytes(rowBuf, pattern, caseInsensitive) {
					dst = append(dst, uint32(i))
				}
			}
		} else if id == v.numTemplates && v.residualRows > 0 {
			if resHit[resCur] {
				dst = append(dst, uint32(i))
			}
			resCur++
		}
	}
	return dst, true, nil
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func byteEqFold(a, b byte, caseInsensitive bool) bool {
	if caseInsensitive {
		return toLowerASCII(a) == toLowerASCII(b)
	}
	return a == b
}

func bytesHasPrefixFold(s, pfx []byte, caseInsensitive bool) bool {
	if len(s) < len(pfx) {
		return false
	}
	if !caseInsensitive {
		return bytes.HasPrefix(s, pfx)
	}
	for i := 0; i < len(pfx); i++ {
		if toLowerASCII(s[i]) != toLowerASCII(pfx[i]) {
			return false
		}
	}
	return true
}

func bytesContainsFold(s, sub []byte, caseInsensitive bool) bool {
	if len(sub) == 0 {
		return true
	}
	if !caseInsensitive {
		return bytes.Contains(s, sub)
	}
	limit := len(s) - len(sub)
	first := toLowerASCII(sub[0])
	for i := 0; i <= limit; i++ {
		if toLowerASCII(s[i]) != first {
			continue
		}
		ok := true
		for j := 1; j < len(sub); j++ {
			if toLowerASCII(s[i+j]) != toLowerASCII(sub[j]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func longestUnescapedLiteralRun(p string) (string, bool) {
	bestStart, bestLen := 0, 0
	curStart := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '%' || c == '_' || c == '\\' {
			if l := i - curStart; l > bestLen {
				bestStart = curStart
				bestLen = l
			}
			if c == '\\' && i+1 < len(p) {
				i++
			}
			curStart = i + 1
		}
	}
	if l := len(p) - curStart; l > bestLen {
		bestStart = curStart
		bestLen = l
	}
	if bestLen == 0 {
		return "", false
	}
	return p[bestStart : bestStart+bestLen], true
}

func bytesContainsFoldString(s []byte, sub string, caseInsensitive bool) bool {
	return bytesContainsFold(s, byteview.Bytes(sub), caseInsensitive)
}

func asPurePrefixPattern(p string) (string, bool) {
	if len(p) == 0 || p[len(p)-1] != '%' {
		return "", false
	}
	for i := 0; i < len(p)-1; i++ {
		if p[i] == '%' || p[i] == '_' || p[i] == '\\' {
			return "", false
		}
	}
	return p[:len(p)-1], true
}

func asPureSubstringPattern(p string) (string, bool) {
	if len(p) < 2 || p[0] != '%' || p[len(p)-1] != '%' {
		return "", false
	}
	for i := 1; i < len(p)-1; i++ {
		if p[i] == '%' || p[i] == '_' || p[i] == '\\' {
			return "", false
		}
	}
	return p[1 : len(p)-1], true
}

// litContainedInSingleSlot reports whether a pure substring literal lit
// (already proven not to occur inside any static part of td) cannot possibly
// cross any static-part boundary, guaranteeing any match lies strictly inside
// a single variable slot.
func (td *tplDef) litContainedInSingleSlot(lit []byte, caseInsensitive bool) bool {
	if len(lit) == 0 {
		return false
	}
	for p := 0; p <= td.numSlots; p++ {
		part := td.parts[p]
		if len(part) == 0 {
			continue
		}
		if bytesContainsFold(lit, part, caseInsensitive) {
			return false
		}
		maxOvl := min(len(part), len(lit)-1)
		if p < td.numSlots {
			// Check non-empty suffix of part == prefix of lit.
			for k := 1; k <= maxOvl; k++ {
				if bytesHasPrefixFold(lit, part[len(part)-k:], caseInsensitive) {
					return false
				}
			}
		}
		if p > 0 {
			// Check non-empty prefix of part == suffix of lit.
			for k := 1; k <= maxOvl; k++ {
				if bytesHasPrefixFold(lit[len(lit)-k:], part[:k], caseInsensitive) {
					return false
				}
			}
		}
	}
	return true
}

func isAllASCIIDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(b) > 0
}

func (sc *CompressedOpScratch) tplBytesSlotCanMatchSubstring(enc Encoding, data []byte, rows int, lit []byte, pattern string, caseInsensitive bool) bool {
	switch enc {
	case EncConst:
		if len(data) < 4 {
			return true
		}
		val := data[4:]
		if caseInsensitive && !isASCIIBytes(val) {
			return true
		}
		return bytesContainsFold(val, lit, caseInsensitive)
	case EncDict:
		var offsBuf []uint32
		if sc != nil {
			offsBuf = sc.dictOffs
		}
		v, offs, err := parseDictBytesMeta(data, rows, offsBuf)
		if sc != nil {
			sc.dictOffs = offs
		}
		if err != nil {
			return true
		}
		for d := 0; d < v.dictCount; d++ {
			entry := v.entryAt(d)
			if caseInsensitive && !isASCIIBytes(entry) {
				return true
			}
			if bytesContainsFold(entry, lit, caseInsensitive) {
				return true
			}
		}
		return false
	case EncRLE:
		var offsBuf []uint32
		if sc != nil {
			offsBuf = sc.dictOffs
		}
		dc, lens, arena, offs, _, _, err := parseRLEBytesMeta(data, rows, offsBuf)
		if sc != nil {
			sc.dictOffs = offs
		}
		if err != nil {
			return true
		}
		for d := 0; d < dc; d++ {
			entry := rleBytesEntryAt(lens, arena, offs, d)
			if caseInsensitive && !isASCIIBytes(entry) {
				return true
			}
			if bytesContainsFold(entry, lit, caseInsensitive) {
				return true
			}
		}
		return false
	case EncFSST:
		fv, err := parseFSSTMeta(data, rows)
		if err != nil {
			return true
		}
		qBloom, hasQBloom := extractLikeTrigramBloom(pattern)
		if !hasQBloom {
			return true
		}
		for b := 0; b < fv.numBlocks; b++ {
			if caseInsensitive && fv.blockHasFoldToASCII(b) {
				return true
			}
			if fv.blockMatchesBloom(b, &qBloom) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// matchLikeBytes implements zero-allocation UTF-8-aware SQL LIKE matching
// ('%', '_', and '\' escapes), advancing by rune for '_' and backtracking.
func matchLikeBytes(s []byte, pat string, caseInsensitive bool) bool {
	si, pi := 0, 0
	starPI, starSI := -1, 0
	for si < len(s) {
		if pi < len(pat) {
			if pat[pi] == '%' {
				starPI = pi
				starSI = si
				pi++
				continue
			}
			if pat[pi] == '\\' && pi+1 < len(pat) {
				if s[si] < 0x80 && pat[pi+1] < 0x80 {
					if byteEqFold(s[si], pat[pi+1], caseInsensitive) {
						si++
						pi += 2
						continue
					}
				} else {
					_, sn := utf8.DecodeRune(s[si:])
					_, pn := utf8.DecodeRuneInString(pat[pi+1:])
					if sn == pn && string(s[si:si+sn]) == pat[pi+1:pi+1+pn] {
						si += sn
						pi += 1 + pn
						continue
					}
				}
			} else if pat[pi] == '_' {
				if s[si] < 0x80 {
					si++
				} else {
					_, sn := utf8.DecodeRune(s[si:])
					si += sn
				}
				pi++
				continue
			} else if s[si] < 0x80 && pat[pi] < 0x80 {
				if byteEqFold(s[si], pat[pi], caseInsensitive) {
					si++
					pi++
					continue
				}
			} else {
				_, sn := utf8.DecodeRune(s[si:])
				_, pn := utf8.DecodeRuneInString(pat[pi:])
				if sn == pn && string(s[si:si+sn]) == pat[pi:pi+pn] {
					si += sn
					pi += pn
					continue
				}
			}
		}
		if starPI != -1 {
			pi = starPI + 1
			if s[starSI] < 0x80 {
				starSI++
			} else {
				_, sn := utf8.DecodeRune(s[starSI:])
				starSI += sn
			}
			si = starSI
		} else {
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '%' {
		pi++
	}
	return pi == len(pat)
}

// planSubstrInt64 attempts to prove that a case-sensitive substring literal
// (already proven absent from every static part of td) can ONLY occur across
// a single TypeInt64 slot p as suffix(parts[p]) + digits + prefix(parts[p+1]).
// Returns impossible=true when the anchored digits cannot be a canonical
// non-negative int64 (e.g. leading zero "01" or overflow), or matched=true
// with exact closed int64 ranges for slot p.
func (td *tplDef) planSubstrInt64(lit []byte, pattern string, sc *CompressedOpScratch) (slotIdx int, ranges [19]i64Range, nRanges int, matched, impossible bool) {
	if len(lit) == 0 || len(lit) > 128 || isAllASCIIDigits(lit) {
		return 0, ranges, 0, false, false
	}
	found := false
	var fSlot, fStart, fEnd int
	for p := 0; p < td.numSlots; p++ {
		if td.slots[p].colType != TypeInt64 {
			continue
		}
		suf := td.parts[p]
		pre := td.parts[p+1]
		for a := 1; a < len(lit); a++ {
			if isASCIIDigit(lit[a-1]) {
				continue
			}
			if !bytes.HasSuffix(suf, lit[:a]) {
				continue
			}
			b := a
			for b < len(lit) && isASCIIDigit(lit[b]) {
				b++
			}
			if b == a {
				continue
			}
			if b < len(lit) {
				if !bytes.HasPrefix(pre, lit[b:]) {
					continue
				}
			} else if len(pre) > 0 && isASCIIDigit(pre[0]) {
				continue
			}
			if found {
				// Multiple candidate anchor positions -> decline.
				return 0, ranges, 0, false, false
			}
			found = true
			fSlot, fStart, fEnd = p, a, b
		}
	}
	if !found {
		return 0, ranges, 0, false, false
	}

	// Prove lit cannot match anywhere else inside td:
	// - no interior part may appear inside lit (except parts[fSlot+1] at fEnd)
	// - no other slot q != fSlot may produce or cross lit.
	for r := 1; r < td.numSlots; r++ {
		part := td.parts[r]
		if len(part) == 0 {
			continue
		}
		if r == fSlot && bytes.HasPrefix(lit, part) {
			if bytes.Contains(lit[1:], part) {
				return 0, ranges, 0, false, false
			}
			continue
		}
		if r == fSlot+1 && fEnd < len(lit) && bytes.HasPrefix(part, lit[fEnd:]) {
			if bytes.Contains(lit[:fEnd], part) {
				return 0, ranges, 0, false, false
			}
			continue
		}
		if bytes.Contains(lit, part) {
			return 0, ranges, 0, false, false
		}
	}
	for q := 0; q < td.numSlots; q++ {
		if q == fSlot {
			continue
		}
		sm := &td.slots[q]
		if sm.colType == TypeInt64 {
			// Reject if lit could cross slot q via any (a, b) with digits lit[a:b].
			suf := td.parts[q]
			pre := td.parts[q+1]
			for a := 0; a < len(lit); a++ {
				if a > 0 && !bytes.HasSuffix(suf, lit[:a]) {
					continue
				}
				for b := a + 1; b <= len(lit); b++ {
					if !isASCIIDigit(lit[b-1]) {
						break
					}
					if b < len(lit) && !bytes.HasPrefix(pre, lit[b:]) {
						continue
					}
					return 0, ranges, 0, false, false
				}
			}
		} else {
			// TypeBytes slot q: reject if lit overlaps boundary or slot can match substring.
			suf := td.parts[q]
			pre := td.parts[q+1]
			maxOvl := min(len(suf), len(lit)-1)
			for k := 1; k <= maxOvl; k++ {
				if bytes.HasPrefix(lit, suf[len(suf)-k:]) {
					return 0, ranges, 0, false, false
				}
			}
			maxOvl = min(len(pre), len(lit)-1)
			for k := 1; k <= maxOvl; k++ {
				if bytes.HasPrefix(lit[len(lit)-k:], pre[:k]) {
					return 0, ranges, 0, false, false
				}
			}
			if sc.tplBytesSlotCanMatchSubstring(sm.enc, sm.data, td.rows, lit, pattern, false) {
				return 0, ranges, 0, false, false
			}
		}
	}

	digits := lit[fStart:fEnd]
	if fEnd < len(lit) {
		v, ok := isCanonicalNonNegInt64(digits)
		if !ok {
			return 0, ranges, 0, false, true
		}
		ranges[0] = i64Range{lo: v, hi: v}
		return fSlot, ranges, 1, true, false
	}
	ranges, nRanges = int64PrefixRanges(digits)
	if nRanges == 0 {
		return 0, ranges, 0, false, true
	}
	return fSlot, ranges, nRanges, true, false
}

// evalTplBytesSlotPrefix evaluates case-sensitive LIKE 'prefix%' on slot slotIdx
// when that slot is EncConst, EncRLE, EncDict, or EncRaw. Returns ambiguous=true
// if any row shorter than rem requires checking beyond td.parts[slotIdx+1].
func (sc *CompressedOpScratch) evalTplBytesSlotPrefix(td *tplDef, slotIdx int, rem []byte, lo, hi int, hits []bool) (ambiguous bool, err error) {
	slot := td.slots[slotIdx]
	nextPart := td.parts[slotIdx+1]
	matchEntry := func(e []byte) (hit bool, amb bool) {
		if len(e) >= len(rem) {
			return bytes.HasPrefix(e, rem), false
		}
		if !bytes.HasPrefix(rem, e) {
			return false, false
		}
		tail := rem[len(e):]
		if len(tail) <= len(nextPart) {
			return bytes.HasPrefix(nextPart, tail), false
		}
		if slotIdx+1 >= td.numSlots {
			return false, false
		}
		if !bytes.HasPrefix(tail, nextPart) {
			return false, false
		}
		return false, true
	}
	switch slot.enc {
	case EncConst:
		val, err := parseConstBytes(slot.data, false)
		if err != nil {
			return false, err
		}
		hit, amb := matchEntry(val)
		if amb {
			return true, nil
		}
		if hit {
			for i := range hits {
				hits[i] = true
			}
		}
		return false, nil

	case EncRLE:
		dc, lens, arena, offs, runs, rData, err := parseRLEBytesMeta(slot.data, td.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return false, err
		}
		words := NullWords(dc)
		clear(sc.matchBits[:words])
		for d := 0; d < dc; d++ {
			hit, amb := matchEntry(rleBytesEntryAt(lens, arena, offs, d))
			if amb {
				return true, nil
			}
			if hit {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
			}
		}
		row, off := 0, 0
		for r := 0; r < runs; r++ {
			runLen := int(binary.LittleEndian.Uint16(rData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(rData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > td.rows || code >= uint32(dc) {
				return false, ErrCorruptStream
			}
			runEnd := row + runLen
			if runEnd > lo && row < hi && (sc.matchBits[code>>6]>>(code&63))&1 != 0 {
				a, b := max(row, lo), min(runEnd, hi)
				for ri := a; ri < b; ri++ {
					hits[ri-lo] = true
				}
			}
			row = runEnd
		}
		if row != td.rows {
			return false, ErrCorruptStream
		}
		return false, nil

	case EncDict:
		v, offs, err := parseDictBytesMeta(slot.data, td.rows, sc.dictOffs)
		sc.dictOffs = offs
		if err != nil {
			return false, err
		}
		words := NullWords(v.dictCount)
		clear(sc.matchBits[:words])
		matchCount := 0
		for d := 0; d < v.dictCount; d++ {
			hit, amb := matchEntry(v.entryAt(d))
			if amb {
				return true, nil
			}
			if hit {
				sc.matchBits[d>>6] |= uint64(1) << (uint(d) & 63)
				matchCount++
			}
		}
		if matchCount == 0 {
			return false, nil
		}
		if matchCount == v.dictCount {
			for i := range hits {
				hits[i] = true
			}
			return false, nil
		}
		for ri := lo; ri < hi; ri++ {
			c := uint32(unpackBitWidthAt(v.packed, ri, v.bw))
			if c >= uint32(v.dictCount) {
				return false, ErrCorruptStream
			}
			if (sc.matchBits[c>>6]>>(c&63))&1 != 0 {
				hits[ri-lo] = true
			}
		}
		return false, nil

	case EncRaw:
		arenaLen, err := parseRawArenaLen(slot.data)
		if err != nil {
			return false, err
		}
		metaBytes := uint64(4) + uint64(td.rows)*4
		if metaBytes+uint64(arenaLen) != uint64(len(slot.data)) {
			return false, ErrCorruptStream
		}
		rawArena := slot.data[int(metaBytes):]
		var arenaOff uint64
		for ri := 0; ri < td.rows; ri++ {
			lU32 := binary.LittleEndian.Uint32(slot.data[4+ri*4 : 8+ri*4])
			if lU32 > MaxCellLen || arenaOff+uint64(lU32) > uint64(arenaLen) {
				return false, ErrCorruptStream
			}
			start := int(arenaOff)
			arenaOff += uint64(lU32)
			if ri >= lo && ri < hi {
				hit, amb := matchEntry(rawArena[start : start+int(lU32)])
				if amb {
					return true, nil
				}
				if hit {
					hits[ri-lo] = true
				}
			}
		}
		if arenaOff != uint64(arenaLen) {
			return false, ErrCorruptStream
		}
		return false, nil

	default:
		return true, nil
	}
}
