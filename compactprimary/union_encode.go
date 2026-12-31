package compactprimary

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

type unionKeyEntry struct {
	quoted   []byte
	unquoted []byte
}

type unionKeySpan struct {
	qStart, qEnd uint32
	uStart, uEnd uint32
}

// UnionScratch holds reusable heap buffers for encoding canonical JSON objects
// into a single VCS1 union-template shape entry with zero steady-state
// allocations.
type UnionScratch struct {
	members      []UnionMember
	rowMemStart  []uint32
	rowMemEnd    []uint32
	keyHeap      []byte
	keySpans     []unionKeySpan
	keyBuckets   []int32
	keys         []unionKeyEntry
	unquotedHeap []byte
	order        []int
	oldToNew     []uint16
	denseMap     []int
	rowCols      []uint16
	colPop       []int
	varIndex     []int
	always       []byte
	rawMasks     []byte
	dictMasks    []byte
	dictBuckets  []int32
	dictCodes    []byte
	dictCodeList []uint16
	denseValues  [][]byte
	colOffsets   []int
	cursor       []int
	kvCountsRaw  [][]byte
	kvKeysRaw    [][]byte
	kvValsRaw    [][]byte
	kvCountArena []byte
	kvCountEnds  []uint32
	keyBlock     []byte
	stream       compactstream.Scratch
}

// ClearBorrowed drops input and dictionary views after the last union
// stream has been emitted. It also clears slots beyond a shorter retry.
func (u *UnionScratch) ClearBorrowed() {
	clear(u.keys[:cap(u.keys)])
	u.keys = u.keys[:0]
	for _, rows := range [...][][]byte{u.denseValues, u.kvCountsRaw, u.kvKeysRaw, u.kvValsRaw} {
		clear(rows[:cap(rows)])
	}
	u.denseValues = u.denseValues[:0]
	u.kvCountsRaw = u.kvCountsRaw[:0]
	u.kvKeysRaw = u.kvKeysRaw[:0]
	u.kvValsRaw = u.kvValsRaw[:0]
	u.stream.ClearBorrowed()
}

func resetUnionBuckets(buf []int32, entries int) []int32 {
	size := 16
	target := entries*2 + 16
	for size < target {
		size <<= 1
	}
	buf = slices.Grow(buf[:0], size)[:size]
	for i := range buf {
		buf[i] = -1
	}
	return buf
}

func (u *UnionScratch) findKeySlot(unquoted []byte) (slot int, bucket uint64) {
	mask := uint64(len(u.keyBuckets) - 1)
	bucket = fnv1a64(unquoted) & mask
	for {
		s := u.keyBuckets[bucket]
		if s < 0 {
			return -1, bucket
		}
		ks := u.keySpans[s]
		if bytes.Equal(u.unquotedHeap[ks.uStart:ks.uEnd], unquoted) {
			return int(s), bucket
		}
		bucket = (bucket + 1) & mask
	}
}

func (u *UnionScratch) lookupKey(unquoted []byte) int {
	slot, _ := u.findKeySlot(unquoted)
	return slot
}

func (u *UnionScratch) insertKey(quoted, unquoted []byte) int {
	if len(u.keySpans)*2+1 >= len(u.keyBuckets) {
		newSize := max(len(u.keyBuckets)*2, 64)
		u.keyBuckets = resetUnionBuckets(u.keyBuckets, newSize/2)
		mask := uint64(len(u.keyBuckets) - 1)
		for i, ks := range u.keySpans {
			idx := fnv1a64(u.unquotedHeap[ks.uStart:ks.uEnd]) & mask
			for u.keyBuckets[idx] >= 0 {
				idx = (idx + 1) & mask
			}
			u.keyBuckets[idx] = int32(i)
		}
	}
	slot, bucket := u.findKeySlot(unquoted)
	if slot >= 0 {
		return slot
	}
	qStart := uint32(len(u.keyHeap))
	u.keyHeap = append(u.keyHeap, quoted...)
	uStart := uint32(len(u.unquotedHeap))
	u.unquotedHeap = append(u.unquotedHeap, unquoted...)
	id := len(u.keySpans)
	u.keySpans = append(u.keySpans, unionKeySpan{
		qStart: qStart, qEnd: uint32(len(u.keyHeap)),
		uStart: uStart, uEnd: uint32(len(u.unquotedHeap)),
	})
	u.keyBuckets[bucket] = int32(id)
	return id
}

func (u *UnionScratch) findOrInsertDictMask(m []byte, varMaskBytes int) uint16 {
	mask := uint64(len(u.dictBuckets) - 1)
	idx := fnv1a64(m) & mask
	for {
		slot := u.dictBuckets[idx]
		if slot < 0 {
			code := len(u.dictMasks) / varMaskBytes
			u.dictMasks = append(u.dictMasks, m...)
			u.dictBuckets[idx] = int32(code)
			return uint16(code)
		}
		off := int(slot) * varMaskBytes
		if bytes.Equal(u.dictMasks[off:off+varMaskBytes], m) {
			return uint16(slot)
		}
		idx = (idx + 1) & mask
	}
}

func (u *UnionScratch) buildPresenceMasks(rows, varCols, varMaskBytes int) (maskMode uint8, maskPayload []byte) {
	if varCols == 0 {
		return UnionMaskAllPresent, nil
	}
	rawBytes := rows * varMaskBytes
	u.rawMasks = slices.Grow(u.rawMasks[:0], rawBytes)[:rawBytes]
	clear(u.rawMasks)
	for ord := range rows {
		base := ord * varMaskBytes
		for m := u.rowMemStart[ord]; m < u.rowMemEnd[ord]; m++ {
			dc := u.denseMap[u.rowCols[m]]
			if dc < 0 {
				continue
			}
			if vIdx := u.varIndex[dc]; vIdx >= 0 {
				u.rawMasks[base+(vIdx>>3)] |= byte(1) << uint(vIdx&7)
			}
		}
	}
	if varMaskBytes > 0 {
		u.dictBuckets = resetUnionBuckets(u.dictBuckets, rows)
		u.dictMasks = u.dictMasks[:0]
		u.dictCodeList = slices.Grow(u.dictCodeList[:0], rows)[:rows]
		for ord := range rows {
			u.dictCodeList[ord] = u.findOrInsertDictMask(u.rawMasks[ord*varMaskBytes:(ord+1)*varMaskBytes], varMaskBytes)
		}
		dictCount := len(u.dictMasks) / varMaskBytes
		if dictCount >= 2 && dictCount < rows {
			dictWidth := bits.Len(uint(dictCount - 1))
			codeBytes := (rows*dictWidth + 7) / 8
			totalDict := 2 + len(u.dictMasks) + codeBytes
			if totalDict < rawBytes {
				u.dictCodes = slices.Grow(u.dictCodes[:0], totalDict)[:totalDict]
				clear(u.dictCodes)
				binary.LittleEndian.PutUint16(u.dictCodes, uint16(dictCount))
				copy(u.dictCodes[2:], u.dictMasks)
				codeDst := u.dictCodes[2+len(u.dictMasks):]
				for ord, code := range u.dictCodeList {
					compactstream.CompactPutBits(codeDst, ord*dictWidth, dictWidth, uint64(code))
				}
				return UnionMaskDict, u.dictCodes
			}
		}
	}
	return UnionMaskRaw, u.rawMasks
}

// EncodeUnionObjects encodes a slice of canonical JSON object byte slices
// into a single VCS1 union-template shape entry, appending it to dst.
// It returns the updated dst, the stripe flags set by encoded streams
// (FlagHasUnion | optional FlagHasStructural / FlagHasTableDict), and any error.
//
// Keys inside each object must be canonical JSON strings strictly sorted in
// unquoted UTF-8 order. Singleton columns (popcount == 1) are automatically
// folded into a trailing KV bag when total singleton pairs >= UnionKVThreshold.
func (u *UnionScratch) EncodeUnionObjects(
	dst []byte,
	docs [][]byte,
	dict *tabledict.TableDict,
) ([]byte, uint8, error) {
	nRows := len(docs)
	if nRows < 1 || nRows > StripeMaxRows {
		return dst, 0, fmt.Errorf("%w: union row count %d", ErrInvalidWrite, nRows)
	}
	u.stream.SetTableDict(dict)
	u.members = u.members[:0]
	u.rowMemStart = slices.Grow(u.rowMemStart[:0], nRows)[:nRows]
	u.rowMemEnd = slices.Grow(u.rowMemEnd[:0], nRows)[:nRows]
	u.unquotedHeap = u.unquotedHeap[:0]
	u.keyHeap = u.keyHeap[:0]
	u.keys = u.keys[:0]
	u.keySpans = u.keySpans[:0]
	u.keyBuckets = resetUnionBuckets(u.keyBuckets, 32)

	var keyBuf [256]byte
	for r, doc := range docs {
		mStart := len(u.members)
		var ok bool
		u.members, ok = ScanCanonicalObjectMembers(doc, u.members)
		if !ok {
			return dst, 0, fmt.Errorf("%w: union doc %d is not a canonical JSON object", ErrInvalidWrite, r)
		}
		u.rowMemStart[r] = uint32(mStart)
		u.rowMemEnd[r] = uint32(len(u.members))
		var prevUnq []byte
		var prevBuf [256]byte
		for m := mStart; m < len(u.members); m++ {
			quoted := doc[u.members[m].KeyStart:u.members[m].KeyEnd]
			unq, valid := UnquoteUnionKey(quoted, keyBuf[:0])
			if !valid {
				return dst, 0, fmt.Errorf("%w: union doc %d invalid key", ErrInvalidWrite, r)
			}
			if m > mStart && bytes.Compare(prevUnq, unq) >= 0 {
				return dst, 0, fmt.Errorf("%w: union doc %d keys not strictly sorted", ErrInvalidWrite, r)
			}
			if len(unq) <= len(prevBuf) {
				prevUnq = prevBuf[:copy(prevBuf[:], unq)]
			} else {
				prevUnq = bytes.Clone(unq)
			}
			u.insertKey(quoted, unq)
		}
	}

	cols := len(u.keySpans)
	if cols > UnionMaxCols {
		return dst, 0, fmt.Errorf("%w: union column count %d exceeds %d", ErrInvalidWrite, cols, UnionMaxCols)
	}
	u.order = slices.Grow(u.order[:0], cols)[:cols]
	for i := range cols {
		u.order[i] = i
	}
	keySpans := u.keySpans
	slices.SortFunc(u.order, func(a, b int) int {
		return bytes.Compare(
			u.unquotedHeap[keySpans[a].uStart:keySpans[a].uEnd],
			u.unquotedHeap[keySpans[b].uStart:keySpans[b].uEnd],
		)
	})
	u.oldToNew = slices.Grow(u.oldToNew[:0], cols)[:cols]
	u.keys = slices.Grow(u.keys[:0], cols)[:cols]
	for newCol, oldCol := range u.order {
		u.oldToNew[oldCol] = uint16(newCol)
		ks := keySpans[oldCol]
		u.keys[newCol] = unionKeyEntry{
			quoted:   u.keyHeap[ks.qStart:ks.qEnd],
			unquoted: u.unquotedHeap[ks.uStart:ks.uEnd],
		}
	}

	totalMembers := len(u.members)
	u.rowCols = slices.Grow(u.rowCols[:0], totalMembers)[:totalMembers]
	u.colPop = slices.Grow(u.colPop[:0], cols)[:cols]
	clear(u.colPop)
	for r, doc := range docs {
		for m := u.rowMemStart[r]; m < u.rowMemEnd[r]; m++ {
			quoted := doc[u.members[m].KeyStart:u.members[m].KeyEnd]
			unq, _ := UnquoteUnionKey(quoted, keyBuf[:0])
			col := u.oldToNew[u.lookupKey(unq)]
			u.rowCols[m] = col
			u.colPop[col]++
		}
	}

	singletonCols := 0
	for c := range cols {
		if u.colPop[c] == 1 {
			singletonCols++
		}
	}
	hasKV := singletonCols >= UnionKVThreshold
	u.denseMap = slices.Grow(u.denseMap[:0], cols)[:cols]
	denseCols := 0
	for c := range cols {
		if hasKV && u.colPop[c] == 1 {
			u.denseMap[c] = -1
			continue
		}
		u.denseMap[c] = denseCols
		denseCols++
	}

	allMaskBytes := (denseCols + 7) / 8
	u.always = slices.Grow(u.always[:0], allMaskBytes)[:allMaskBytes]
	clear(u.always)
	u.varIndex = slices.Grow(u.varIndex[:0], denseCols)[:denseCols]
	varCols := 0
	for c := range cols {
		dc := u.denseMap[c]
		if dc < 0 {
			continue
		}
		if u.colPop[c] == nRows {
			u.always[dc>>3] |= byte(1) << uint(dc&7)
			u.varIndex[dc] = -1
		} else {
			u.varIndex[dc] = varCols
			varCols++
		}
	}
	varMaskBytes := (varCols + 7) / 8
	maskMode, maskPayload := u.buildPresenceMasks(nRows, varCols, varMaskBytes)

	u.keyBlock = u.keyBlock[:0]
	for c := range cols {
		if u.denseMap[c] < 0 {
			continue
		}
		q := u.keys[c].quoted
		var lenBuf [10]byte
		n := compactstream.PutCompactUvarint(lenBuf[:], uint64(len(q)))
		u.keyBlock = append(u.keyBlock, lenBuf[:n]...)
		u.keyBlock = append(u.keyBlock, q...)
	}

	// Build dense column offsets and gather cell byte slices.
	u.colOffsets = slices.Grow(u.colOffsets[:0], denseCols+1)[:denseCols+1]
	totalDense := 0
	for c := range cols {
		dc := u.denseMap[c]
		if dc < 0 {
			continue
		}
		u.colOffsets[dc] = totalDense
		totalDense += u.colPop[c]
	}
	u.colOffsets[denseCols] = totalDense
	u.denseValues = slices.Grow(u.denseValues[:0], totalDense)[:totalDense]
	u.cursor = slices.Grow(u.cursor[:0], denseCols)[:denseCols]
	copy(u.cursor, u.colOffsets[:denseCols])

	if hasKV {
		u.kvCountsRaw = slices.Grow(u.kvCountsRaw[:0], nRows)[:nRows]
		u.kvCountArena = u.kvCountArena[:0]
		u.kvCountEnds = slices.Grow(u.kvCountEnds[:0], nRows)[:nRows]
		u.kvKeysRaw = slices.Grow(u.kvKeysRaw[:0], singletonCols)[:singletonCols]
		u.kvValsRaw = slices.Grow(u.kvValsRaw[:0], singletonCols)[:singletonCols]
	}
	kvPos := 0
	for r, doc := range docs {
		kvCnt := 0
		for m := u.rowMemStart[r]; m < u.rowMemEnd[r]; m++ {
			col := u.rowCols[m]
			dc := u.denseMap[col]
			mem := u.members[m]
			if dc < 0 {
				u.kvKeysRaw[kvPos] = doc[mem.KeyStart:mem.KeyEnd]
				u.kvValsRaw[kvPos] = doc[mem.ValStart:mem.ValEnd]
				kvPos++
				kvCnt++
				continue
			}
			u.denseValues[u.cursor[dc]] = doc[mem.ValStart:mem.ValEnd]
			u.cursor[dc]++
		}
		if hasKV {
			u.kvCountArena = strconv.AppendInt(u.kvCountArena, int64(kvCnt), 10)
			u.kvCountEnds[r] = uint32(len(u.kvCountArena))
		}
	}
	if hasKV {
		prev := uint32(0)
		for r := range nRows {
			end := u.kvCountEnds[r]
			u.kvCountsRaw[r] = u.kvCountArena[prev:end]
			prev = end
		}
	}

	flags := FlagHasUnion
	entryStart := len(dst)
	var zeroHdr [ShapeHeaderBytes]byte
	dst = append(dst, zeroHdr[:]...)
	binary.LittleEndian.PutUint32(dst[entryStart:], uint32(nRows))
	binary.LittleEndian.PutUint16(dst[entryStart+4:], uint16(denseCols))
	dst[entryStart+6] = ShapeUnion
	dst[entryStart+7] = maskMode
	if hasKV {
		dst[entryStart+7] |= UnionFlagHasKV
	}

	tmplStart := len(dst)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(u.keyBlock)))
	dst = append(dst, u.keyBlock...)
	dst = append(dst, u.always...)
	if dict != nil {
		if tplID, ok := dict.LookupTemplate(dst[tmplStart:]); ok {
			dst = dst[:tmplStart]
			dst[entryStart+6] = ShapeUnionDictTpl
			dst = binary.LittleEndian.AppendUint16(dst, tplID)
			flags |= FlagHasTableDict
		}
	}
	dst = append(dst, maskPayload...)
	binary.LittleEndian.PutUint32(dst[entryStart+8:], uint32(len(dst)-tmplStart))

	streamsStart := len(dst)
	for dc := range denseCols {
		vals := u.denseValues[u.colOffsets[dc]:u.colOffsets[dc+1]]
		enc := u.stream.EncodeInto(vals)
		if enc.Kind() == compactstream.KindStructural {
			flags |= FlagHasStructural
		}
		if enc.Kind() == compactstream.KindDictFSST {
			flags |= FlagHasTableDict
		}
		var err error
		dst, err = enc.AppendBinary(dst)
		if err != nil {
			return dst[:entryStart], 0, err
		}
	}
	if hasKV {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(singletonCols))
		for _, kvVals := range [3][][]byte{u.kvCountsRaw, u.kvKeysRaw[:kvPos], u.kvValsRaw[:kvPos]} {
			enc := u.stream.EncodeInto(kvVals)
			if enc.Kind() == compactstream.KindStructural {
				flags |= FlagHasStructural
			}
			if enc.Kind() == compactstream.KindDictFSST {
				flags |= FlagHasTableDict
			}
			var err error
			dst, err = enc.AppendBinary(dst)
			if err != nil {
				return dst[:entryStart], 0, err
			}
		}
	}
	binary.LittleEndian.PutUint32(dst[entryStart+12:], uint32(len(dst)-streamsStart))
	return dst, flags, nil
}
