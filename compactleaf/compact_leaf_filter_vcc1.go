package compactleaf

import (
	"encoding/binary"
	"github.com/thesyncim/vibecodec/compactstream"
	"math/bits"
)

func (v *StripeView) hasVCC1() bool {
	return v != nil && len(v.Payload) >= 12 && v.Payload[11]&compactPrimaryHasVCC1 != 0
}

// loadVCC1RefStreams admits and strictly validates the first
// min(entry.Template.Holes, compactstream.VCCMaxRefHoles) streams of entry into refs so
// CrossDelta and CrossFD streams can resolve acyclic refHole chains with zero
// heap allocations.
func loadVCC1RefStreams(
	entry ShapeView,
	leafRows int,
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount *int,
) bool {
	n := entry.Template.Holes
	if n > compactstream.VCCMaxRefHoles {
		n = compactstream.VCCMaxRefHoles
	}
	raw := entry.StreamRaw
	for h := range n {
		st, admitted := compactstream.AdmittedWithDict(raw, entry.Dict)
		if !admitted || !st.MatchesShapeRows(entry.Rows, leafRows) {
			*refCount = 0
			return false
		}
		if st.Kind() == compactstream.KindCrossDelta {
			if len(st.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
				*refCount = 0
				return false
			}
			refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles {
				*refCount = 0
				return false
			}
			ref := &refs[refHole]
			if st.Data()[3]&compactstream.VCCStreamFlagDate != 0 {
				if ref.Kind() != compactstream.KindDate {
					*refCount = 0
					return false
				}
			} else if !compactstream.IsVCCIntBaseKind(ref.Kind()) {
				*refCount = 0
				return false
			}
		} else if st.Kind() == compactstream.KindCrossFD {
			if len(st.Data()) < compactstream.VCCCrossFDHeaderBytes || st.DictCount() == 0 {
				*refCount = 0
				return false
			}
			refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
			refDictCount := int(binary.LittleEndian.Uint16(st.Data()[2:]))
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles {
				*refCount = 0
				return false
			}
			ref := &refs[refHole]
			if ref.Kind() != compactstream.KindDictionary || ref.DictCount() != refDictCount {
				*refCount = 0
				return false
			}
		}
		refs[h] = st
		raw = raw[st.Encoded():]
	}
	*refCount = n
	return true
}

func walkVCC1Chain(refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, hole int, depKind uint8, minHdr int, chain *[compactstream.VCCMaxRefHoles]int) (base, depth int, ok bool) {
	if hole < 0 || hole >= refCount || hole >= compactstream.VCCMaxRefHoles {
		return 0, 0, false
	}
	cur := hole
	for {
		st := &refs[cur]
		if st.Kind() != depKind {
			return cur, depth, true
		}
		if depth >= compactstream.VCCMaxRefHoles || len(st.Data()) < minHdr {
			return 0, 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
		if refHole >= cur || refHole >= refCount {
			return 0, 0, false
		}
		chain[depth] = cur
		depth++
		cur = refHole
	}
}

// resolveVCC1IntAt resolves an integer or date value at (hole, row) through an
// acyclic chain of CrossDelta streams in O(depth) with zero allocations.
func resolveVCC1IntAt(refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, hole, row int) (val int64, isDate, ok bool) {
	var chain [compactstream.VCCMaxRefHoles]int
	base, depth, ok := walkVCC1Chain(refs, refCount, hole, compactstream.KindCrossDelta, compactstream.VCCCrossDeltaHeaderBytes, &chain)
	if !ok {
		return 0, false, false
	}
	val, ok = refs[base].VCCIntAt(row)
	if !ok {
		return 0, false, false
	}
	isDate = refs[base].Kind() == compactstream.KindDate
	for i := depth - 1; i >= 0; i-- {
		if val, isDate, ok = refs[chain[i]].DecodeCrossDeltaAt(row, val); !ok {
			return 0, false, false
		}
	}
	return val, isDate, true
}

// resolveVCC1DictIDAt resolves a dictionary ID at (hole, row) through an
// acyclic chain of CrossFD streams in O(depth) with zero allocations.
func resolveVCC1DictIDAt(refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, hole, row int) (uint32, bool) {
	var chain [compactstream.VCCMaxRefHoles]int
	base, depth, ok := walkVCC1Chain(refs, refCount, hole, compactstream.KindCrossFD, compactstream.VCCCrossFDHeaderBytes, &chain)
	if !ok {
		return 0, false
	}
	refID, ok := refs[base].VCCDictIDAt(row)
	if !ok {
		return 0, false
	}
	for i := depth - 1; i >= 0; i-- {
		bID, bOK := refs[chain[i]].CrossFDIDAt(row, refID)
		if !bOK {
			return 0, false
		}
		refID = uint32(bID)
	}
	return refID, true
}

// decodeCrossDeltaValueAt decodes a CrossDelta stream st at row given validated
// refs (handling both direct base references and multi-hop CrossDelta chains).
func decodeCrossDeltaValueAt(st *compactstream.View, refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, row int) (val int64, isDate, ok bool) {
	if st.Kind() != compactstream.KindCrossDelta || len(st.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
		return 0, false, false
	}
	refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
	refVal, _, refOK := resolveVCC1IntAt(refs, refCount, refHole, row)
	if !refOK {
		return 0, false, false
	}
	return st.DecodeCrossDeltaAt(row, refVal)
}

// decodeCrossFDValueIDAt decodes a CrossFD stream st's dictionary ID at row
// given validated refs.
func decodeCrossFDValueIDAt(st *compactstream.View, refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, row int) (int, bool) {
	if st.Kind() != compactstream.KindCrossFD || len(st.Data()) < compactstream.VCCCrossFDHeaderBytes {
		return 0, false
	}
	refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
	refID, refOK := resolveVCC1DictIDAt(refs, refCount, refHole, row)
	if !refOK {
		return 0, false
	}
	return st.CrossFDIDAt(row, refID)
}

// appendStreamValueVCC1 appends row's canonical JSON spelling for any stream
// kind, including CrossDelta and CrossFD when sc.vccRefValid is true.
func appendStreamValueVCC1(dst []byte, st *compactstream.View, row int, sc *LateMatScratch) ([]byte, bool) {
	switch st.Kind() {
	case compactstream.KindCrossDelta:
		if sc == nil || !sc.vccRefValid {
			return dst, false
		}
		val, isDate, ok := decodeCrossDeltaValueAt(st, &sc.vccRefs, sc.vccRefCount, row)
		if !ok {
			return dst, false
		}
		if isDate {
			return compactstream.AppendCompactDate(dst, int32(val)), true
		}
		return compactstream.AppendCanonicalInt(dst, val), true
	case compactstream.KindCrossFD:
		if sc == nil || !sc.vccRefValid {
			return dst, false
		}
		bID, ok := decodeCrossFDValueIDAt(st, &sc.vccRefs, sc.vccRefCount, row)
		if !ok {
			return dst, false
		}
		entry, ok := st.DictionaryEntry(bID)
		if !ok {
			return dst, false
		}
		return append(dst, entry...), true
	default:
		return st.AppendValue(dst, row)
	}
}

func vcc1SeekRow(excData []byte, excCount, stride, targetRow int, curIdx *int) (int, bool) {
	idx := *curIdx
	for idx < excCount && int(binary.LittleEndian.Uint16(excData[idx*stride:])) < targetRow {
		idx++
	}
	*curIdx = idx
	if idx < excCount && int(binary.LittleEndian.Uint16(excData[idx*stride:])) == targetRow {
		return idx * stride, true
	}
	return 0, false
}

// vcc1CrossFDExcCursor advances monotonically across sorted CrossFD exceptions.
func vcc1CrossFDExcSeek(excData []byte, excCount, stride, targetRow int, curIdx *int) (bID int, hit bool) {
	off, ok := vcc1SeekRow(excData, excCount, stride, targetRow, curIdx)
	if !ok {
		return 0, false
	}
	if stride == 3 {
		return int(excData[off+2]), true
	}
	return int(binary.LittleEndian.Uint16(excData[off+2:])), true
}

// vcc1CrossDeltaExcSeek advances monotonically across sorted CrossDelta exceptions.
func vcc1CrossDeltaExcSeek(excData []byte, excCount, targetRow int, curIdx *int) (val int64, hit bool) {
	off, ok := vcc1SeekRow(excData, excCount, compactstream.VCCCrossDeltaExcBytes, targetRow, curIdx)
	if !ok {
		return 0, false
	}
	return int64(binary.LittleEndian.Uint64(excData[off+2:])), true
}

func vcc1MapDictMatch(dst, src *[4]uint64, mapData []byte, refDictCount, colDictCount, mapWidth int) {
	clear(dst[:])
	for a := range refDictCount {
		bID := compactstream.ReadCrossFDMapID(mapData, a, mapWidth)
		if bID < colDictCount && src[bID>>6]&(uint64(1)<<uint(bID&63)) != 0 {
			dst[a>>6] |= uint64(1) << uint(a&63)
		}
	}
}

func vcc1ExcLowerBound(excData []byte, excCount, stride, base int) int {
	lo, hi := 0, excCount
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int(binary.LittleEndian.Uint16(excData[mid*stride:])) < base {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

type vcc1FORRef struct {
	ok     bool
	base   int64
	width  int
	packed []byte
}

func vcc1DirectFOR(ref *compactstream.View) vcc1FORRef {
	if ref.Kind() != compactstream.KindFOR || len(ref.Data()) < 8 {
		return vcc1FORRef{}
	}
	return vcc1FORRef{
		ok:     true,
		base:   int64(binary.LittleEndian.Uint64(ref.Data())),
		width:  int(ref.Width()),
		packed: ref.Data()[8:],
	}
}

func (f vcc1FORRef) at(row int) int64 {
	switch f.width {
	case 0:
		return f.base
	case 8:
		return int64(uint64(f.base) + uint64(f.packed[row]))
	case 16:
		return int64(uint64(f.base) + uint64(binary.LittleEndian.Uint16(f.packed[row*2:row*2+2])))
	case 32:
		return int64(uint64(f.base) + uint64(binary.LittleEndian.Uint32(f.packed[row*4:row*4+4])))
	default:
		return int64(uint64(f.base) + compactstream.ReadBits(f.packed, row*f.width, f.width))
	}
}

func vcc1CrossDeltaRow(ref *vcc1FORRef, refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, refHole, row int, minDelta int64, wBits int, packed []byte) (int64, bool) {
	var refVal int64
	if ref.ok {
		refVal = ref.at(row)
	} else {
		var ok bool
		refVal, _, ok = resolveVCC1IntAt(refs, refCount, refHole, row)
		if !ok {
			return 0, false
		}
	}
	switch wBits {
	case 0:
		return refVal + minDelta, true
	case 8:
		return refVal + minDelta + int64(packed[row]), true
	case 16:
		return refVal + minDelta + int64(binary.LittleEndian.Uint16(packed[row*2:row*2+2])), true
	default:
		return refVal + minDelta + int64(compactstream.ReadBits(packed, row*wBits, wBits)), true
	}
}

func vcc1CrossFDRowOK(ref *compactstream.View, directRef bool, rw int, rData []byte, refs *[compactstream.VCCMaxRefHoles]compactstream.View, refCount, refHole, refDictCount, row int, vccDictMatch *[4]uint64) bool {
	var aID uint32
	if directRef {
		aID = uint32(compactstream.ReadBits(rData, row*rw, rw))
	} else {
		var ok bool
		aID, ok = resolveVCC1DictIDAt(refs, refCount, refHole, row)
		if !ok {
			return false
		}
	}
	return int(aID) < refDictCount && vccDictMatch[aID>>6]&(uint64(1)<<uint(aID&63)) != 0
}

func evalVCC1FallbackOnChunk(st *compactstream.View, p *LeafPredicate, base int, mask *leafSelMask, sc *LateMatScratch) {
	aw := mask.activeWords()
	for wi := range aw {
		w := mask.words[wi]
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			local := wi*64 + bit
			raw, ok := appendStreamValueVCC1(sc.rawBuf[:0], st, base+local, sc)
			if !ok {
				mask.clearBit(local)
				continue
			}
			sc.rawBuf = raw
			if !p.matchesValue(raw, true) {
				mask.clearBit(local)
			}
		}
	}
}

// evalCrossFDPredicateOnChunk evaluates predicates over a CrossFD column by
// translating the predicate's matching colB dictID bitmap through fdMap onto
// refHole's packed dictionary IDs (zero string decoding per row, single
// advancing exception cursor, 0 B/0 allocs warm).
func evalCrossFDPredicateOnChunk(st *compactstream.View,
	p *LeafPredicate,
	base, chunkRows int,
	mask *leafSelMask,
	sc *LateMatScratch,
) bool {
	if !sc.vccRefValid || len(st.Data()) < compactstream.VCCCrossFDHeaderBytes {
		return false
	}
	refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
	refDictCount := int(binary.LittleEndian.Uint16(st.Data()[2:]))
	excCount := int(binary.LittleEndian.Uint16(st.Data()[4:]))
	mapWidth := int(st.Data()[6])
	if refHole >= sc.vccRefCount || (mapWidth != 1 && mapWidth != 2) {
		return false
	}
	ref := &sc.vccRefs[refHole]

	aw := mask.activeWords()
	// Register-width bitmap pushdown when both dictionaries fit in 256 entries.
	if st.DictCount() <= 256 && refDictCount <= 256 {
		switch p.Op {
		case LeafPredEqInt, LeafPredRangeInt, LeafPredEqString, LeafPredPrefixString, LeafPredInStrings,
			LeafPredEqDecimal, LeafPredRangeDecimal, LeafPredIsNull, LeafPredIsNotNull, LeafPredIsMissing:
			fillDictMatch(st, &sc.dictMatch, p)
			mapLen := refDictCount * mapWidth
			mapData := st.Data()[compactstream.VCCCrossFDHeaderBytes : compactstream.VCCCrossFDHeaderBytes+mapLen]
			excData := st.Data()[compactstream.VCCCrossFDHeaderBytes+mapLen:]
			stride := 2 + mapWidth
			vcc1MapDictMatch(&sc.vccDictMatch, &sc.dictMatch, mapData, refDictCount, st.DictCount(), mapWidth)

			excIdx := 0
			directRef := ref.Kind() == compactstream.KindDictionary
			rw := int(ref.Width())
			rData := ref.Data()
			if excCount == 0 && directRef {
				switch rw {
				case 4:
					for wi := range aw {
						w := mask.words[wi]
						for w != 0 {
							bit := bits.TrailingZeros64(w)
							w &= w - 1
							local := wi*64 + bit
							row := base + local
							b := rData[row>>1]
							var aID uint32
							if row&1 == 0 {
								aID = uint32(b & 0x0f)
							} else {
								aID = uint32(b >> 4)
							}
							if int(aID) >= refDictCount || sc.vccDictMatch[aID>>6]&(uint64(1)<<uint(aID&63)) == 0 {
								mask.clearBit(local)
							}
						}
					}
					return true
				case 8:
					for wi := range aw {
						w := mask.words[wi]
						for w != 0 {
							bit := bits.TrailingZeros64(w)
							w &= w - 1
							local := wi*64 + bit
							aID := uint32(rData[base+local])
							if int(aID) >= refDictCount || sc.vccDictMatch[aID>>6]&(uint64(1)<<uint(aID&63)) == 0 {
								mask.clearBit(local)
							}
						}
					}
					return true
				}
			}
			for wi := range aw {
				w := mask.words[wi]
				for w != 0 {
					bit := bits.TrailingZeros64(w)
					w &= w - 1
					local := wi*64 + bit
					row := base + local
					if excCount != 0 {
						if bID, hit := vcc1CrossFDExcSeek(excData, excCount, stride, row, &excIdx); hit {
							if bID >= st.DictCount() || sc.dictMatch[bID>>6]&(uint64(1)<<uint(bID&63)) == 0 {
								mask.clearBit(local)
							}
							continue
						}
					}
					if !vcc1CrossFDRowOK(ref, directRef, rw, rData, &sc.vccRefs, sc.vccRefCount, refHole, refDictCount, row, &sc.vccDictMatch) {
						mask.clearBit(local)
					}
				}
			}
			return true
		}
	}

	// Generic fallback (e.g. >256 dict entries or timestamp/UUID/IP ops).
	evalVCC1FallbackOnChunk(st, p, base, mask, sc)
	return true
}

// evalCrossDeltaPredicateOnChunk evaluates predicates over a CrossDelta column
// directly in int64 arithmetic when !isDate (zero ASCII formatting, single
// advancing exception cursor, 0 B/0 allocs warm).
func evalCrossDeltaPredicateOnChunk(st *compactstream.View,
	p *LeafPredicate,
	base, chunkRows int,
	mask *leafSelMask,
	sc *LateMatScratch,
) bool {
	if !sc.vccRefValid || len(st.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
		return false
	}
	bw := st.Data()[2]
	isDate := st.Data()[3]&compactstream.VCCStreamFlagDate != 0
	// CrossDelta values are always present and non-null.
	if p.Op == LeafPredIsNull || p.Op == LeafPredIsMissing || p.Op == LeafPredIsNotNull {
		hit := p.Op == LeafPredIsNotNull
		if p.Negate {
			hit = !hit
		}
		if !hit {
			mask.clear(chunkRows)
		}
		return true
	}

	aw := mask.activeWords()
	if !isDate && (p.Op == LeafPredEqInt || p.Op == LeafPredRangeInt) {
		refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
		if refHole >= sc.vccRefCount {
			return false
		}
		ref := &sc.vccRefs[refHole]
		minDelta := int64(binary.LittleEndian.Uint64(st.Data()[4:]))
		excCount := int(binary.LittleEndian.Uint32(st.Data()[12:]))
		packedLen := compactstream.VCCPackedBytes(st.Count(), bw)
		packed := st.Data()[compactstream.VCCCrossDeltaHeaderBytes : compactstream.VCCCrossDeltaHeaderBytes+packedLen]
		excData := st.Data()[compactstream.VCCCrossDeltaHeaderBytes+packedLen:]
		excIdx := 0
		forRef := vcc1DirectFOR(ref)
		wBits := int(bw)
		for wi := range aw {
			w := mask.words[wi]
			for w != 0 {
				bit := bits.TrailingZeros64(w)
				w &= w - 1
				local := wi*64 + bit
				row := base + local
				var iv int64
				if excCount != 0 {
					if ev, hit := vcc1CrossDeltaExcSeek(excData, excCount, row, &excIdx); hit {
						iv = ev
						goto check
					}
				}
				{
					var ok bool
					iv, ok = vcc1CrossDeltaRow(&forRef, &sc.vccRefs, sc.vccRefCount, refHole, row, minDelta, wBits, packed)
					if !ok {
						mask.clearBit(local)
						continue
					}
				}
			check:
				if !p.matchesInt64(iv) {
					mask.clearBit(local)
				}
			}
		}
		return true
	}

	// Date CrossDelta or string/decimal/timestamp predicate fallback.
	evalVCC1FallbackOnChunk(st, p, base, mask, sc)
	return true
}

// aggVCC1Row aggregates one row of a CrossDelta or CrossFD stream with
// zero JSON parsing and zero heap allocations warm.
func aggVCC1Row(st *compactstream.View, sp *LeafAggSpec, row int, acc *LeafAggAcc, sc *LateMatScratch) bool {
	if sc == nil || !sc.vccRefValid {
		return false
	}
	switch st.Kind() {
	case compactstream.KindCrossDelta:
		if sp.Op == LeafAggCount {
			acc.Count++
			return true
		}
		val, isDate, ok := decodeCrossDeltaValueAt(st, &sc.vccRefs, sc.vccRefCount, row)
		if !ok {
			return false
		}
		if !isDate && (sp.Op == LeafAggSumInt || sp.Op == LeafAggMinInt || sp.Op == LeafAggMaxInt) {
			return acc.addInt(val, sp.Op)
		}
		if isDate {
			raw := compactstream.AppendCompactDate(sc.rawBuf[:0], int32(val))
			sc.rawBuf = raw
			return sp.aggregateRaw(raw, acc)
		}
		raw := compactstream.AppendCanonicalInt(sc.rawBuf[:0], val)
		sc.rawBuf = raw
		return sp.aggregateRaw(raw, acc)
	case compactstream.KindCrossFD:
		bID, ok := decodeCrossFDValueIDAt(st, &sc.vccRefs, sc.vccRefCount, row)
		if !ok {
			return false
		}
		raw, ok := st.DictionaryEntry(bID)
		if !ok {
			return false
		}
		return sp.aggregateRaw(raw, acc)
	default:
		return false
	}
}

// aggCrossDeltaGroupOnChunk fuses COUNT/SUM/MIN/MAX over a CrossDelta integer
// column in one pass with hoisted directFOR ref decode and a single advancing
// exception cursor (zero per-row ref-chain walk or binary search).
func aggCrossDeltaGroupOnChunk(st *compactstream.View,
	specs []LeafAggSpec,
	acc []LeafAggAcc,
	groupMask uint32,
	base, chunkRows int,
	mask *leafSelMask,
	surv int,
	sc *LateMatScratch,
) bool {
	if sc == nil || !sc.vccRefValid || len(st.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
		return false
	}
	isDate := st.Data()[3]&compactstream.VCCStreamFlagDate != 0
	if isDate {
		return false
	}
	needSum := false
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		switch specs[idx].Op {
		case LeafAggCount, LeafAggMinInt, LeafAggMaxInt:
		case LeafAggSumInt:
			needSum = true
		default:
			return false
		}
	}
	refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
	if refHole >= sc.vccRefCount {
		return false
	}
	bw := st.Data()[2]
	minDelta := int64(binary.LittleEndian.Uint64(st.Data()[4:]))
	excCount := int(binary.LittleEndian.Uint32(st.Data()[12:]))
	packedLen := compactstream.VCCPackedBytes(st.Count(), bw)
	packed := st.Data()[compactstream.VCCCrossDeltaHeaderBytes : compactstream.VCCCrossDeltaHeaderBytes+packedLen]
	excData := st.Data()[compactstream.VCCCrossDeltaHeaderBytes+packedLen:]
	forRef := vcc1DirectFOR(&sc.vccRefs[refHole])
	wBits := int(bw)
	excIdx := 0
	if excCount != 0 {
		excIdx = vcc1ExcLowerBound(excData, excCount, compactstream.VCCCrossDeltaExcBytes, base)
	}
	var sumVal int64
	var minVal, maxVal int64
	hasVal := false
	aw := mask.activeWords()
	for wi := range aw {
		w := mask.words[wi]
		off := base + wi*64
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			row := off + bit
			var iv int64
			if excCount != 0 {
				if ev, hit := vcc1CrossDeltaExcSeek(excData, excCount, row, &excIdx); hit {
					iv = ev
					goto accum
				}
			}
			{
				var ok bool
				iv, ok = vcc1CrossDeltaRow(&forRef, &sc.vccRefs, sc.vccRefCount, refHole, row, minDelta, wBits, packed)
				if !ok {
					return false
				}
			}
		accum:
			if needSum {
				if !hasVal {
					sumVal = iv
				} else {
					var ok bool
					sumVal, ok = checkedAddInt64(sumVal, iv)
					if !ok {
						return false
					}
				}
			}
			if !hasVal {
				minVal, maxVal = iv, iv
				hasVal = true
			} else {
				if iv < minVal {
					minVal = iv
				}
				if iv > maxVal {
					maxVal = iv
				}
			}
		}
	}
	if !hasVal {
		return true
	}
	return commitFORGroupAggs(specs, acc, groupMask, surv, minVal, maxVal, sumVal, needSum)
}

// aggCrossFDGroupOnChunk fuses COUNT over a CrossFD dictionary column by
// mapping non-null colB dictIDs through fdMap onto refHole's packed IDs
// with an advancing exception cursor (zero string decoding per row).
func aggCrossFDGroupOnChunk(st *compactstream.View,
	specs []LeafAggSpec,
	acc []LeafAggAcc,
	groupMask uint32,
	base, chunkRows int,
	mask *leafSelMask,
	surv int,
	sc *LateMatScratch,
) bool {
	if sc == nil || !sc.vccRefValid || len(st.Data()) < compactstream.VCCCrossFDHeaderBytes {
		return false
	}
	// Only fast-path COUNT groups here; other ops fall through cleanly.
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		if specs[idx].Op != LeafAggCount {
			return false
		}
	}
	refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
	refDictCount := int(binary.LittleEndian.Uint16(st.Data()[2:]))
	excCount := int(binary.LittleEndian.Uint16(st.Data()[4:]))
	mapWidth := int(st.Data()[6])
	if refHole >= sc.vccRefCount || (mapWidth != 1 && mapWidth != 2) || st.DictCount() > 256 || refDictCount > 256 {
		return false
	}
	clear(sc.dictMatch[:])
	for id := range st.DictCount() {
		entry, ok := st.DictionaryEntry(id)
		if !ok {
			return false
		}
		if len(entry) != 4 || entry[0] != 'n' || entry[1] != 'u' || entry[2] != 'l' || entry[3] != 'l' {
			sc.dictMatch[id>>6] |= uint64(1) << uint(id&63)
		}
	}
	mapLen := refDictCount * mapWidth
	mapData := st.Data()[compactstream.VCCCrossFDHeaderBytes : compactstream.VCCCrossFDHeaderBytes+mapLen]
	excData := st.Data()[compactstream.VCCCrossFDHeaderBytes+mapLen:]
	stride := 2 + mapWidth
	vcc1MapDictMatch(&sc.vccDictMatch, &sc.dictMatch, mapData, refDictCount, st.DictCount(), mapWidth)
	ref := &sc.vccRefs[refHole]
	directRef := ref.Kind() == compactstream.KindDictionary
	rw := int(ref.Width())
	rData := ref.Data()
	excIdx := 0
	if excCount != 0 {
		excIdx = vcc1ExcLowerBound(excData, excCount, stride, base)
	}
	var nn int64
	aw := mask.activeWords()
	for wi := range aw {
		w := mask.words[wi]
		off := base + wi*64
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			row := off + bit
			if excCount != 0 {
				if bID, hit := vcc1CrossFDExcSeek(excData, excCount, stride, row, &excIdx); hit {
					if bID < st.DictCount() && sc.dictMatch[bID>>6]&(uint64(1)<<uint(bID&63)) != 0 {
						nn++
					}
					continue
				}
			}
			if vcc1CrossFDRowOK(ref, directRef, rw, rData, &sc.vccRefs, sc.vccRefCount, refHole, refDictCount, row, &sc.vccDictMatch) {
				nn++
			}
		}
	}
	for gm := groupMask; gm != 0; {
		idx := bits.TrailingZeros32(gm)
		gm &= gm - 1
		acc[idx].Count += nn
	}
	return true
}
