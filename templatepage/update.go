package templatepage

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibecodec/bp128"
	"github.com/thesyncim/vibecodec/crc32cpatch"
)

// RowUpdate specifies a replacement value for a single row in a VTP1 page.
type RowUpdate struct {
	Row    int
	IsNull bool
	Value  []byte
}

// UpdateResult reports the updated VTP1 page and metadata describing how the
// update was applied.
type UpdateResult struct {
	// Page holds the updated, validated VTP1 page bytes.
	Page []byte
	// NeedsReencode is true once cumulative page growth exceeds 75% (three
	// quarters) of what the format originally saved vs OrigBaselineBytes, or
	// when updates changed template membership / NULL bitmap layout.
	NeedsReencode bool
	// ChangedParts is the number of individual part streams modified.
	ChangedParts int
	// ReusedParts is the number of unchanged part streams copied untouched.
	ReusedParts int
	// InPlace is true when all modifications fit inside existing stream
	// capacities (no stream offset shifting required) and CRC-32C was updated
	// via crc32cpatch.
	InPlace bool
}

const maxTotalParts = MaxTemplates * MaxParts

type partKey struct {
	tpl  int
	part int
}

type subEdit struct {
	subIdx int
	val    []byte
}

type updatedPart struct {
	kind      PartKind
	flags     uint8
	param     uint16
	bitWidth  uint8
	streamOff int
	streamLen int
	streamCap int
	inPlace   bool
}

// UpdateScratch holds caller-owned reusable buffers for zero-allocation warm
// UpdateRowsInto calls.
//
// Ownership and lifetime:
//   - Callers may reuse UpdateScratch across sequential UpdateRowsInto calls.
//   - UpdateResult.Page returned by UpdateRowsInto is backed by dst (when
//     cap(dst) is sufficient) or a newly allocated slice, and never retains
//     references into UpdateScratch or src. Callers may immediately reuse or
//     Reset the scratch buffer after the call returns.
//   - Passing a nil *UpdateScratch allocates a temporary scratch struct for that
//     call.
//   - UpdateScratch is not safe for concurrent use by multiple goroutines.
type UpdateScratch struct {
	page        Page
	litBuf      [MaxParts + 1][]byte
	partBuf     [MaxParts]PartDesc
	sorted      []RowUpdate
	splitBuf    [MaxParts][]byte
	curVal      []byte
	dictOffs    []uint32
	partMap     [maxTotalParts]int32 // maps tpl*MaxParts+part -> active index + 1 (0 = absent)
	activeKeys  []partKey
	editBuckets [][]subEdit
	rebuilt     []updatedPart
	streamArena []byte
	enc         EncodeScratch
	fbArena     []byte
	fbRows      [][]byte
	fbNulls     []uint64
}

// Reset clears per-call logical state while retaining allocated backing capacity
// for subsequent UpdateRowsInto calls. Safe to call on a nil receiver.
func (sc *UpdateScratch) Reset() {
	if sc == nil {
		return
	}
	for _, k := range sc.activeKeys {
		sc.partMap[k.tpl*MaxParts+k.part] = 0
	}
	sc.activeKeys = sc.activeKeys[:0]
	for i := range sc.editBuckets {
		sc.editBuckets[i] = sc.editBuckets[i][:0]
	}
	sc.rebuilt = sc.rebuilt[:0]
	sc.sorted = sc.sorted[:0]
	sc.curVal = sc.curVal[:0]
	sc.dictOffs = sc.dictOffs[:0]
	sc.streamArena = sc.streamArena[:0]
	sc.enc.Reset()
	sc.fbArena = sc.fbArena[:0]
	sc.fbRows = sc.fbRows[:0]
	sc.fbNulls = sc.fbNulls[:0]
}

func (sc *UpdateScratch) resetCallState() {
	for _, k := range sc.activeKeys {
		sc.partMap[k.tpl*MaxParts+k.part] = 0
	}
	sc.activeKeys = sc.activeKeys[:0]
	sc.rebuilt = sc.rebuilt[:0]
	sc.streamArena = sc.streamArena[:0]
}

func cmpRowUpdateByRow(a, b RowUpdate) int {
	return a.Row - b.Row
}

func allocDst(dst []byte, n int) []byte {
	if cap(dst) < n {
		return make([]byte, n)
	}
	return dst[:n]
}

// UpdateRows applies updates to src by modifying ONLY the part stream(s) whose
// values actually changed, copying all unchanged templates and part streams
// verbatim without decoding them.
//
// When a modified stream grows beyond its reserved slack capacity, only that
// stream is rebuilt and subsequent stream offsets are adjusted.
// NeedsReencode is signaled once cumulative page growth exceeds 75% of the
// format's original savings (growth * 4 > saved * 3).
//
// The returned page is always strictly valid under Validate.
// Input src is never mutated; a fresh slice is returned on success.
func UpdateRows(src []byte, updates []RowUpdate) (UpdateResult, error) {
	return UpdateRowsInto(nil, src, updates, nil)
}

// UpdateRowsInto applies updates to src into dst[:0] (allocating a fresh slice
// if cap(dst) is insufficient), using caller-owned scratch sc for zero-allocation
// warm updates.
//
// Only part streams whose values actually changed are modified; unchanged
// templates and part streams are copied verbatim without decoding. Fixed-size
// edits fitting existing stream capacities update CRC-32C via crc32cpatch.
//
// dst must not overlap src, and src is never mutated. Passing sc == nil
// allocates a temporary scratch buffer for the call. UpdateResult.Page never
// retains references into sc or src.
func UpdateRowsInto(dst, src []byte, updates []RowUpdate, sc *UpdateScratch) (UpdateResult, error) {
	if sc == nil {
		sc = &UpdateScratch{}
	}
	sc.resetCallState()
	p := &sc.page
	if err := OpenInto(p, src); err != nil {
		return UpdateResult{}, err
	}
	if len(updates) == 0 {
		out := allocDst(dst, len(src))
		copy(out, src)
		totalParts := 0
		for t := range int(p.numTemplates) {
			totalParts += int(p.tplMeta[t].numParts)
		}
		return UpdateResult{
			Page:          out,
			NeedsReencode: p.NeedsReencode(),
			ChangedParts:  0,
			ReusedParts:   totalParts,
			InPlace:       true,
		}, nil
	}

	// Copy updates into scratch, validate bounds, sort by row, and reject duplicates.
	if cap(sc.sorted) < len(updates) {
		sc.sorted = make([]RowUpdate, len(updates))
	} else {
		sc.sorted = sc.sorted[:len(updates)]
	}
	for i, u := range updates {
		if u.Row < 0 || u.Row >= p.rowCount {
			return UpdateResult{}, ErrInvalidUpdate
		}
		sc.sorted[i] = u
	}
	sorted := sc.sorted
	if len(sorted) > 1 {
		slices.SortFunc(sorted, cmpRowUpdateByRow)
		for i := 1; i < len(sorted); i++ {
			if sorted[i].Row == sorted[i-1].Row {
				return UpdateResult{}, ErrInvalidUpdate
			}
		}
	}

	// Helper to queue edits only for parts whose value actually differs.
	queueRowEdits := func(tid, sub int, val []byte, lastDictTpl, lastDictPart *int) bool {
		tpl := p.readTemplate(tid, &sc.litBuf, &sc.partBuf)
		if !tpl.Split(val, sc.splitBuf[:tpl.NumParts]) {
			return false
		}
		for pi := range tpl.NumParts {
			pd := &tpl.Parts[pi]
			var dictOffs []uint32
			if pd.Kind == PartDict {
				if tid != *lastDictTpl || pi != *lastDictPart {
					sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
					*lastDictTpl = tid
					*lastDictPart = pi
				}
				dictOffs = sc.dictOffs
			}
			sc.curVal = p.appendPartValue(sc.curVal[:0], pd, sub, dictOffs)
			if bytes.Equal(sc.curVal, sc.splitBuf[pi]) {
				continue
			}
			slot := tid*MaxParts + pi
			idx := int(sc.partMap[slot]) - 1
			if idx < 0 {
				idx = len(sc.activeKeys)
				sc.partMap[slot] = int32(idx + 1)
				sc.activeKeys = append(sc.activeKeys, partKey{tpl: tid, part: pi})
				if len(sc.editBuckets) <= idx {
					sc.editBuckets = append(sc.editBuckets, nil)
				}
				sc.editBuckets[idx] = sc.editBuckets[idx][:0]
			}
			sc.editBuckets[idx] = append(sc.editBuckets[idx], subEdit{subIdx: sub, val: sc.splitBuf[pi]})
		}
		return true
	}

	// Map each updated row to (tplID, subIdx) and verify NULL status &
	// template compatibility (canonical single-way split).
	needFallbackReencode := false
	lastDictTpl, lastDictPart := -1, -1
	if len(p.nullBitmap) == 0 && p.idBitWidth == 0 {
		// Single-template non-null page: subIdx == u.Row in O(len(updates)).
		for _, u := range sorted {
			if u.IsNull || !queueRowEdits(0, u.Row, u.Value, &lastDictTpl, &lastDictPart) {
				needFallbackReencode = true
				break
			}
		}
	} else {
		var tplCursor [MaxTemplates]int
		var idChunk [128]uint32
		chunkOff, chunkLen, chunkPos := 0, 0, 0
		uIdx := 0
		for r := 0; r < p.rowCount && uIdx < len(sorted); r++ {
			isNull := p.IsNull(r)
			var tid, sub int
			if !isNull {
				if p.idBitWidth > 0 {
					if chunkPos >= chunkLen {
						chunkLen = min(len(idChunk), p.nonNullCount-chunkOff)
						bp128.UnpackSlice(p.idStream, idChunk[:chunkLen], chunkOff, chunkLen, p.idBitWidth)
						chunkOff += chunkLen
						chunkPos = 0
					}
					tid = int(idChunk[chunkPos])
					chunkPos++
				}
				sub = tplCursor[tid]
				tplCursor[tid]++
			}
			if r != sorted[uIdx].Row {
				continue
			}
			u := sorted[uIdx]
			uIdx++
			if u.IsNull != isNull {
				needFallbackReencode = true
				break
			}
			if u.IsNull && isNull {
				continue
			}
			if !queueRowEdits(tid, sub, u.Value, &lastDictTpl, &lastDictPart) {
				needFallbackReencode = true
				break
			}
		}
	}

	if needFallbackReencode {
		return fallbackReencode(dst, p, sorted, sc)
	}

	totalParts := 0
	for t := range int(p.numTemplates) {
		totalParts += int(p.tplMeta[t].numParts)
	}

	// No actual value changes: return untouched copy.
	if len(sc.activeKeys) == 0 {
		out := allocDst(dst, len(src))
		copy(out, src)
		return UpdateResult{
			Page:          out,
			NeedsReencode: p.NeedsReencode(),
			ChangedParts:  0,
			ReusedParts:   totalParts,
			InPlace:       true,
		}, nil
	}

	// Attempt to update ONLY the changed part streams.
	allInPlace := true
	for idx, key := range sc.activeKeys {
		tpl := p.readTemplate(key.tpl, &sc.litBuf, &sc.partBuf)
		pd := &tpl.Parts[key.part]
		var nextLit []byte
		isLast := key.part == tpl.NumParts-1
		if !isLast {
			nextLit = tpl.Literals[key.part+1]
		}
		up, ok := applyPartEdits(p, pd, tpl.RowCount, sc.editBuckets[idx], nextLit, isLast, sc)
		if !ok {
			return fallbackReencode(dst, p, sorted, sc)
		}
		if !up.inPlace || up.streamLen > int(pd.StreamCap) {
			allInPlace = false
		}
		scap := up.streamLen
		if up.streamLen <= int(pd.StreamCap) {
			scap = int(pd.StreamCap)
		} else {
			allInPlace = false
		}
		up.streamCap = scap
		sc.rebuilt = append(sc.rebuilt, up)
	}

	changedParts := len(sc.rebuilt)
	reusedParts := totalParts - changedParts

	// Fast path: all edits fit inside existing stream caps -> patch a copy of src
	// in place. Use GF(2) crc32cpatch.PatchBytes for small dirty spans; use
	// hardware computePageCRC once when dirty spans are large relative to len(out).
	if allInPlace {
		out := allocDst(dst, len(src))
		copy(out, src)
		totalPatched := 0
		for _, key := range sc.activeKeys {
			pd := p.readPartDesc(p.tplMeta[key.tpl].partsOff+uint32(key.part*PartDescSize), int(p.tplMeta[key.tpl].rowCount))
			totalPatched += int(pd.StreamCap)
		}
		usePatch := totalPatched*32 < len(out)
		crc := binary.LittleEndian.Uint32(out[20:24])
		for idx, key := range sc.activeKeys {
			up := &sc.rebuilt[idx]
			pd := p.readPartDesc(p.tplMeta[key.tpl].partsOff+uint32(key.part*PartDescSize), int(p.tplMeta[key.tpl].rowCount))
			off := int(pd.StreamOff)
			newSlice := out[off : off+int(pd.StreamCap)]
			upData := sc.streamArena[up.streamOff : up.streamOff+up.streamLen]
			copy(newSlice, upData)
			// Zero any freed tail slack inside streamCap.
			clear(newSlice[len(upData):])
			if usePatch {
				oldSlice := src[off : off+int(pd.StreamCap)]
				tailZero := len(out) - (off + int(pd.StreamCap))
				crc = crc32cpatch.PatchBytes(crc, oldSlice, newSlice, tailZero)
			}
		}
		if !usePatch {
			crc = computePageCRC(out)
		}
		binary.LittleEndian.PutUint32(out[20:24], crc)
		return UpdateResult{
			Page:          out,
			NeedsReencode: needsReencode(int64(p.origBaseline), int64(p.initEncoded), int64(len(out))),
			ChangedParts:  changedParts,
			ReusedParts:   reusedParts,
			InPlace:       true,
		}, nil
	}

	// Stream-growth path: preserve header/nulls/ids/literals verbatim, copy all
	// UNCHANGED part streams verbatim (zero decode), splice only rebuilt streams,
	// and adjust streamOff/streamLen/streamCap descriptors.
	prefixLen := int(p.streamsStart)
	totalStreams := 0
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &sc.litBuf, &sc.partBuf)
		for pi := range tpl.NumParts {
			if idx := int(sc.partMap[t*MaxParts+pi]) - 1; idx >= 0 {
				totalStreams += sc.rebuilt[idx].streamCap
			} else {
				totalStreams += int(tpl.Parts[pi].StreamCap)
			}
		}
	}
	newTotal := prefixLen + totalStreams
	if newTotal > MaxPageBytes {
		return UpdateResult{}, ErrBounds
	}
	out := allocDst(dst, newTotal)
	copy(out[:prefixLen], src[:prefixLen])

	// Patch part descriptors in-place inside out[:prefixLen] while copying streams.
	descPos := HeaderSize + len(p.nullBitmap) + len(p.idStream)
	curOff := uint32(prefixLen)
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &sc.litBuf, &sc.partBuf)
		descPos += TemplateEntrySize + (tpl.NumParts+1)*2
		for _, lit := range tpl.Literals {
			descPos += len(lit)
		}
		for pi := range tpl.NumParts {
			pd := &tpl.Parts[pi]
			var sLen, sCap uint32
			if idx := int(sc.partMap[t*MaxParts+pi]) - 1; idx >= 0 {
				up := &sc.rebuilt[idx]
				out[descPos] = byte(up.kind)
				out[descPos+1] = up.flags
				binary.LittleEndian.PutUint16(out[descPos+2:descPos+4], up.param)
				out[descPos+4] = up.bitWidth
				sLen = uint32(up.streamLen)
				sCap = uint32(up.streamCap)
				upData := sc.streamArena[up.streamOff : up.streamOff+up.streamLen]
				copy(out[curOff:], upData)
				if sCap > sLen {
					clear(out[curOff+sLen : curOff+sCap])
				}
			} else {
				sLen = pd.StreamLen
				sCap = pd.StreamCap
				// Copy unchanged part stream verbatim — ZERO decode.
				copy(out[curOff:], src[pd.StreamOff:pd.StreamOff+pd.StreamCap])
			}
			binary.LittleEndian.PutUint32(out[descPos+8:descPos+12], curOff)
			binary.LittleEndian.PutUint32(out[descPos+12:descPos+16], sLen)
			binary.LittleEndian.PutUint32(out[descPos+16:descPos+20], sCap)
			curOff += sCap
			descPos += PartDescSize
		}
	}

	crc := computePageCRC(out)
	binary.LittleEndian.PutUint32(out[20:24], crc)

	return UpdateResult{
		Page:          out,
		NeedsReencode: needsReencode(int64(p.origBaseline), int64(p.initEncoded), int64(len(out))),
		ChangedParts:  changedParts,
		ReusedParts:   reusedParts,
		InPlace:       false,
	}, nil
}

func (sc *UpdateScratch) storeStream(kind PartKind, flags uint8, param uint16, bitWidth uint8, data []byte, inPlace bool) updatedPart {
	off := len(sc.streamArena)
	sc.streamArena = append(sc.streamArena, data...)
	return updatedPart{
		kind:      kind,
		flags:     flags,
		param:     param,
		bitWidth:  bitWidth,
		streamOff: off,
		streamLen: len(data),
		inPlace:   inPlace,
	}
}

func applyPartEdits(
	p *Page, pd *PartDesc, rows int, edits []subEdit, nextLit []byte, isLast bool, sc *UpdateScratch,
) (updatedPart, bool) {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		var maxAllowed uint64 = math.MaxUint64
		if pd.Param > 0 && pd.Param < 20 {
			maxAllowed = pow10[pd.Param] - 1
		}
		vals := sc.enc.ensureU64(len(edits))
		minV := pd.base
		maxV := pd.base
		if pd.BitWidth == 64 {
			maxV = math.MaxUint64
		} else if pd.BitWidth > 0 {
			sum, carry := bits.Add64(pd.base, (uint64(1)<<uint(pd.BitWidth))-1, 0)
			if carry != 0 {
				maxV = math.MaxUint64
			} else {
				maxV = sum
			}
		}
		fitsRange := true
		for i, e := range edits {
			var u uint64
			var ok bool
			if pd.Param > 0 {
				u, ok = parseUintFixed(e.val, int(pd.Param))
			} else {
				u, ok = parseUintCanonical(e.val)
			}
			if !ok || u > maxAllowed {
				return updatedPart{}, false
			}
			vals[i] = u
			if u < minV || u > maxV {
				fitsRange = false
			}
		}
		if fitsRange {
			data := sc.enc.ensureCand(len(stream))
			copy(data, stream)
			for i, e := range edits {
				setUint64At(data[8:], e.subIdx, pd.BitWidth, vals[i]-pd.base)
			}
			return sc.storeStream(PartUint, pd.Flags, pd.Param, pd.BitWidth, data, true), true
		}
		// Widen bit width / adjust base by unpacking only this part stream.
		// Copy parsed edit values out of sc.enc.u64Buf? Use sc.enc.i64Buf as edit cache
		// so sc.enc.u64Buf holds all rows cleanly (uint64 bits fit in int64 slice).
		if cap(sc.enc.i64Buf) < len(edits) {
			sc.enc.i64Buf = make([]int64, len(edits))
		} else {
			sc.enc.i64Buf = sc.enc.i64Buf[:len(edits)]
		}
		for i, v := range vals {
			sc.enc.i64Buf[i] = int64(v)
		}
		all := sc.enc.ensureU64(rows)
		newMin := uint64(math.MaxUint64)
		newMax := uint64(0)
		for r := range rows {
			all[r] = pd.base + unpackUint64At(stream[8:], r, pd.BitWidth)
		}
		for i, e := range edits {
			all[e.subIdx] = uint64(sc.enc.i64Buf[i])
		}
		for _, v := range all {
			if v < newMin {
				newMin = v
			}
			if v > newMax {
				newMax = v
			}
		}
		bw := bitWidth64(newMax - newMin)
		for r := range rows {
			all[r] -= newMin
		}
		sLen := 8 + int(packedBytes64(rows, bw))
		data := sc.enc.ensureCand(sLen)
		binary.LittleEndian.PutUint64(data[:8], newMin)
		packUint64Safe(data[8:], all, bw)
		return sc.storeStream(PartUint, pd.Flags, pd.Param, bw, data, false), true

	case PartInt:
		need := len(edits) + rows
		buf := sc.enc.ensureI64(need)
		vals := buf[:len(edits)]
		fitsRange := true
		for i, e := range edits {
			iv, ok := parseIntCanonical(e.val)
			if !ok {
				return updatedPart{}, false
			}
			vals[i] = iv
			delta := uint64(iv) - pd.base
			if pd.BitWidth == 0 && delta != 0 {
				fitsRange = false
			} else if pd.BitWidth < 64 && delta >= (uint64(1)<<uint(pd.BitWidth)) {
				fitsRange = false
			}
		}
		if fitsRange {
			data := sc.enc.ensureCand(len(stream))
			copy(data, stream)
			for i, e := range edits {
				setUint64At(data[8:], e.subIdx, pd.BitWidth, uint64(vals[i])-pd.base)
			}
			return sc.storeStream(PartInt, pd.Flags, 0, pd.BitWidth, data, true), true
		}
		all := buf[len(edits):need]
		for r := range rows {
			all[r] = int64(pd.base + unpackUint64At(stream[8:], r, pd.BitWidth))
		}
		for i, e := range edits {
			all[e.subIdx] = vals[i]
		}
		newMin, newMax := int64(math.MaxInt64), int64(math.MinInt64)
		for _, v := range all {
			if v < newMin {
				newMin = v
			}
			if v > newMax {
				newMax = v
			}
		}
		bw := bitWidth64(uint64(newMax) - uint64(newMin))
		deltas := sc.enc.ensureU64(rows)
		for r, v := range all {
			deltas[r] = uint64(v) - uint64(newMin)
		}
		sLen := 8 + int(packedBytes64(rows, bw))
		data := sc.enc.ensureCand(sLen)
		binary.LittleEndian.PutUint64(data[:8], uint64(newMin))
		packUint64Safe(data[8:], deltas, bw)
		return sc.storeStream(PartInt, pd.Flags, 0, bw, data, false), true

	case PartHex:
		w := int(pd.Param)
		upper := pd.UpperHex()
		data := sc.enc.ensureCand(len(stream))
		copy(data, stream)
		for _, e := range edits {
			if len(e.val) != w {
				return updatedPart{}, false
			}
			nibOff := uint64(e.subIdx) * uint64(w)
			for _, c := range e.val {
				nib, ok := hexNibble(c, upper)
				if !ok {
					return updatedPart{}, false
				}
				bi := nibOff >> 1
				if nibOff&1 == 0 {
					data[bi] = (data[bi] & 0x0F) | (nib << 4)
				} else {
					data[bi] = (data[bi] & 0xF0) | nib
				}
				nibOff++
			}
		}
		return sc.storeStream(PartHex, pd.Flags, pd.Param, 0, data, true), true

	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		if cap(sc.enc.dictEntries) < dc {
			sc.enc.dictEntries = make([][]byte, dc)
		} else {
			sc.enc.dictEntries = sc.enc.dictEntries[:dc]
		}
		entries := sc.enc.dictEntries
		sc.enc.dictHash.reset(dc)
		for d := range dc {
			e := p.dictEntryFromOffs(pd, sc.dictOffs, d)
			entries[d] = e
			sc.enc.dictHash.insert(hashBytesFNV(e), uint32(d))
		}
		allExist := true
		editCodes := sc.enc.ensureDictCodes(len(edits))
		for i, e := range edits {
			if !isLast && containsBoundaryCollision(e.val, nextLit) {
				return updatedPart{}, false
			}
			code, ok := sc.enc.dictHash.lookup(e.val, hashBytesFNV(e.val), entries)
			if !ok {
				allExist = false
			} else {
				editCodes[i] = code
			}
		}
		if allExist {
			// Patch packed codes directly in place in O(len(edits)).
			data := sc.enc.ensureCand(len(stream))
			copy(data, stream)
			if pd.BitWidth > 0 {
				dstCodes := data[pd.dictCodeOff:]
				for i, e := range edits {
					setUint64At(dstCodes, e.subIdx, pd.BitWidth, uint64(editCodes[i]))
				}
			}
			return sc.storeStream(PartDict, pd.Flags, 0, pd.BitWidth, data, true), true
		}
		// Add new dictionary entry(ies), re-sort, and re-pack ONLY this part.
		codes := sc.enc.ensureDictCodes(rows)
		if pd.BitWidth > 0 {
			bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		} else {
			clear(codes)
		}
		vals := sc.enc.ensureVals(rows)
		for r := range rows {
			vals[r] = entries[codes[r]]
		}
		for _, e := range edits {
			vals[e.subIdx] = e.val
		}
		pp, ok := tryBuildDictPart(vals, nextLit, isLast, 0, &sc.enc)
		if !ok {
			// Spill to PartRaw for this slot only.
			rp, rok := tryBuildRawPart(vals, -1, nextLit, isLast, 0, &sc.enc)
			if !rok {
				return updatedPart{}, false
			}
			return sc.storeStream(rp.kind, rp.flags, rp.param, rp.bitWidth, sc.enc.candBuf[:rp.streamLen], false), true
		}
		return sc.storeStream(PartDict, pp.flags, 0, pp.bitWidth, sc.enc.candBuf[:pp.streamLen], false), true

	case PartRaw:
		if pd.Param > 0 {
			w := int(pd.Param)
			sameLen := true
			for _, e := range edits {
				if len(e.val) != w {
					sameLen = false
					break
				}
			}
			if sameLen {
				data := sc.enc.ensureCand(len(stream))
				copy(data, stream)
				for _, e := range edits {
					copy(data[e.subIdx*w:(e.subIdx+1)*w], e.val)
				}
				return sc.storeStream(PartRaw, pd.Flags, pd.Param, 0, data, true), true
			}
		}
		// Variable-length raw rebuild (only this part).
		vals := sc.enc.ensureVals(rows)
		dataBase := int(pd.rawDataOff)
		for r := range rows {
			if pd.Param > 0 {
				w := int(pd.Param)
				vals[r] = stream[r*w : r*w+w]
			} else {
				a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
				b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
				vals[r] = stream[dataBase+int(a) : dataBase+int(b)]
			}
		}
		for _, e := range edits {
			if !isLast && containsBoundaryCollision(e.val, nextLit) {
				return updatedPart{}, false
			}
			vals[e.subIdx] = e.val
		}
		rp, ok := tryBuildRawPart(vals, -1, nextLit, isLast, 0, &sc.enc)
		if !ok {
			return updatedPart{}, false
		}
		return sc.storeStream(PartRaw, rp.flags, rp.param, 0, sc.enc.candBuf[:rp.streamLen], false), true
	}
	return updatedPart{}, false
}

// fallbackReencode decodes the page, applies sorted updates, and re-encodes
// using scratch buffers. Always sets NeedsReencode = true so callers know
// template layout changed.
func fallbackReencode(dst []byte, p *Page, sorted []RowUpdate, sc *UpdateScratch) (UpdateResult, error) {
	var err error
	sc.fbArena, sc.fbRows, err = p.DecodeAllInto(sc.fbArena, sc.fbRows)
	if err != nil {
		return UpdateResult{}, err
	}
	rows := sc.fbRows
	nullWords := (p.rowCount + 63) >> 6
	var nulls []uint64
	if p.nullCount > 0 {
		if cap(sc.fbNulls) < nullWords {
			sc.fbNulls = make([]uint64, nullWords)
		} else {
			sc.fbNulls = sc.fbNulls[:nullWords]
			clear(sc.fbNulls)
		}
		nulls = sc.fbNulls
		for r := range p.rowCount {
			if p.IsNull(r) {
				nulls[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
	}
	for _, u := range sorted {
		if u.IsNull {
			if nulls == nil {
				if cap(sc.fbNulls) < nullWords {
					sc.fbNulls = make([]uint64, nullWords)
				} else {
					sc.fbNulls = sc.fbNulls[:nullWords]
					clear(sc.fbNulls)
				}
				nulls = sc.fbNulls
			}
			nulls[u.Row>>6] |= uint64(1) << (uint(u.Row) & 63)
			rows[u.Row] = nil
		} else {
			if nulls != nil {
				nulls[u.Row>>6] &^= uint64(1) << (uint(u.Row) & 63)
			}
			rows[u.Row] = u.Value
		}
	}
	// Preserve original baseline for savings tracking.
	out, err := EncodeIntoWithScratch(dst, rows, nulls, Options{
		BaselineBytes: max(int(p.origBaseline), defaultBaseline(rows, nulls)+1),
	}, &sc.enc)
	if err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{
		Page:          out,
		NeedsReencode: true,
		ChangedParts:  -1,
		ReusedParts:   0,
		InPlace:       false,
	}, nil
}
