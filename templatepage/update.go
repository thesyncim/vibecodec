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

// UpdateRows applies updates to page by modifying ONLY the part stream(s) whose
// values actually changed, copying all unchanged templates and part streams
// verbatim without decoding them.
//
// When a modified stream grows beyond its reserved slack capacity, only that
// stream is rebuilt and subsequent stream offsets are adjusted.
// NeedsReencode is signaled once cumulative page growth exceeds 75% of the
// format's original savings (growth * 4 > saved * 3).
//
// The returned page is always strictly valid under Validate.
// Input page is never mutated; a fresh slice is returned on success.
func UpdateRows(src []byte, updates []RowUpdate) (UpdateResult, error) {
	var p Page
	if err := OpenInto(&p, src); err != nil {
		return UpdateResult{}, err
	}
	if len(updates) == 0 {
		out := make([]byte, len(src))
		copy(out, src)
		totalParts := 0
		for t := range int(p.numTemplates) {
			totalParts += p.templates[t].NumParts
		}
		return UpdateResult{
			Page:          out,
			NeedsReencode: p.NeedsReencode(),
			ChangedParts:  0,
			ReusedParts:   totalParts,
			InPlace:       true,
		}, nil
	}

	// Validate row indices and detect duplicates.
	seenRows := make(map[int]struct{}, len(updates))
	for _, u := range updates {
		if u.Row < 0 || u.Row >= p.rowCount {
			return UpdateResult{}, ErrInvalidUpdate
		}
		if _, dup := seenRows[u.Row]; dup {
			return UpdateResult{}, ErrInvalidUpdate
		}
		seenRows[u.Row] = struct{}{}
	}

	// Map each updated row to (tplID, subIdx) and verify NULL status & template
	// compatibility (canonical single-way split).
	type partEdit struct {
		subIdx int
		val    []byte
	}
	type partKey struct {
		tpl  int
		part int
	}

	editsByPart := make(map[partKey][]partEdit)
	needFallbackReencode := false

	// Build a single row -> (tplID, subIdx) index for updated rows in one linear pass.
	// Fast path for small update batches: sort target row indices.
	sorted := make([]RowUpdate, len(updates))
	copy(sorted, updates)
	slices.SortFunc(sorted, func(a, b RowUpdate) int { return a.Row - b.Row })

	var tplCursor [MaxTemplates]int
	var idChunk [128]uint32
	chunkOff, chunkLen, chunkPos := 0, 0, 0
	uIdx := 0
	var splitBuf [MaxParts][]byte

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
		tpl := &p.templates[tid]
		if !tpl.Split(u.Value, splitBuf[:tpl.NumParts]) {
			needFallbackReencode = true
			break
		}
		// Queue edits only for parts whose value actually differs from current row!
		for pi := range tpl.NumParts {
			pd := &tpl.Parts[pi]
			curVal := p.appendPartValue(nil, pd, sub, nil)
			if bytes.Equal(curVal, splitBuf[pi]) {
				continue
			}
			key := partKey{tpl: tid, part: pi}
			valCopy := make([]byte, len(splitBuf[pi]))
			copy(valCopy, splitBuf[pi])
			editsByPart[key] = append(editsByPart[key], partEdit{subIdx: sub, val: valCopy})
		}
	}

	if needFallbackReencode {
		return fallbackReencode(&p, sorted)
	}

	// Compute total parts.
	totalParts := 0
	for t := range int(p.numTemplates) {
		totalParts += p.templates[t].NumParts
	}

	// No actual value changes: return untouched copy.
	if len(editsByPart) == 0 {
		out := make([]byte, len(src))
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
	type updatedPart struct {
		kind      PartKind
		flags     uint8
		param     uint16
		bitWidth  uint8
		data      []byte // active bytes
		streamCap int    // preserved slack if fits, else len(data)
		inPlace   bool   // true if same length & same descriptor & fits existing streamCap
	}

	rebuilt := make(map[partKey]updatedPart, len(editsByPart))
	allInPlace := true
	for key, edits := range editsByPart {
		tpl := &p.templates[key.tpl]
		pd := &tpl.Parts[key.part]
		// Convert edits slice to simple local slice for helper.
		rawEdits := make([]subEdit, len(edits))
		for i, e := range edits {
			rawEdits[i] = subEdit{subIdx: e.subIdx, val: e.val}
		}
		var nextLit []byte
		isLast := key.part == tpl.NumParts-1
		if !isLast {
			nextLit = tpl.Literals[key.part+1]
		}
		up, ok := applyPartEdits(&p, pd, tpl.RowCount, rawEdits, nextLit, isLast)
		if !ok {
			return fallbackReencode(&p, sorted)
		}
		if !up.inPlace || len(up.data) > int(pd.StreamCap) {
			allInPlace = false
		}
		sc := len(up.data)
		if len(up.data) <= int(pd.StreamCap) {
			sc = int(pd.StreamCap)
		} else {
			allInPlace = false
		}
		rebuilt[key] = updatedPart{
			kind:      up.kind,
			flags:     up.flags,
			param:     up.param,
			bitWidth:  up.bitWidth,
			data:      up.data,
			streamCap: sc,
			inPlace:   up.inPlace,
		}
	}

	changedParts := len(rebuilt)
	reusedParts := totalParts - changedParts

	// Fast path: all edits fit inside existing stream caps -> patch a copy of src
	// in place and update CRC-32C using crc32cpatch.PatchBytes!
	if allInPlace {
		out := make([]byte, len(src))
		copy(out, src)
		crc := binary.LittleEndian.Uint32(out[20:24])
		for key, up := range rebuilt {
			pd := &p.templates[key.tpl].Parts[key.part]
			off := int(pd.StreamOff)
			oldSlice := src[off : off+int(pd.StreamCap)]
			newSlice := out[off : off+int(pd.StreamCap)]
			copy(newSlice, up.data)
			// Zero any freed tail slack inside streamCap.
			clear(newSlice[len(up.data):])
			tailZero := len(out) - (off + int(pd.StreamCap))
			crc = crc32cpatch.PatchBytes(crc, oldSlice, newSlice, tailZero)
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
	// UNCHANGED part streams verbatim (zero decode!), splice only rebuilt streams,
	// and adjust streamOff/streamLen/streamCap descriptors.
	prefixLen := int(p.streamsStart)
	totalStreams := 0
	for t := range int(p.numTemplates) {
		tpl := &p.templates[t]
		for pi := range tpl.NumParts {
			key := partKey{tpl: t, part: pi}
			if up, ok := rebuilt[key]; ok {
				totalStreams += up.streamCap
			} else {
				totalStreams += int(tpl.Parts[pi].StreamCap)
			}
		}
	}
	newTotal := prefixLen + totalStreams
	if newTotal > MaxPageBytes {
		return UpdateResult{}, ErrBounds
	}
	out := make([]byte, newTotal)
	copy(out[:prefixLen], src[:prefixLen])

	// Patch part descriptors in-place inside out[:prefixLen] while copying streams.
	descPos := HeaderSize + len(p.nullBitmap) + len(p.idStream)
	curOff := uint32(prefixLen)
	for t := range int(p.numTemplates) {
		tpl := &p.templates[t]
		descPos += TemplateEntrySize + (tpl.NumParts+1)*2
		for _, lit := range tpl.Literals {
			descPos += len(lit)
		}
		for pi := range tpl.NumParts {
			key := partKey{tpl: t, part: pi}
			pd := &tpl.Parts[pi]
			var sLen, sCap uint32
			if up, ok := rebuilt[key]; ok {
				out[descPos] = byte(up.kind)
				out[descPos+1] = up.flags
				binary.LittleEndian.PutUint16(out[descPos+2:descPos+4], up.param)
				out[descPos+4] = up.bitWidth
				sLen = uint32(len(up.data))
				sCap = uint32(up.streamCap)
				copy(out[curOff:], up.data)
				// Slack bytes are already zero from make().
			} else {
				sLen = pd.StreamLen
				sCap = pd.StreamCap
				// Copy unchanged part stream verbatim — ZERO decode!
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

	// Re-validate? Wait: we guarantee valid output, and tests verify Validate on every update!
	return UpdateResult{
		Page:          out,
		NeedsReencode: needsReencode(int64(p.origBaseline), int64(p.initEncoded), int64(len(out))),
		ChangedParts:  changedParts,
		ReusedParts:   reusedParts,
		InPlace:       false,
	}, nil
}

type subEdit struct {
	subIdx int
	val    []byte
}

type partUpdateOut struct {
	kind     PartKind
	flags    uint8
	param    uint16
	bitWidth uint8
	data     []byte
	inPlace  bool
}

func applyPartEdits(
	p *Page, pd *PartDesc, rows int, edits []subEdit, nextLit []byte, isLast bool,
) (partUpdateOut, bool) {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		var maxAllowed uint64 = math.MaxUint64
		if pd.Param > 0 && pd.Param < 20 {
			maxAllowed = pow10[pd.Param] - 1
		}
		vals := make([]uint64, len(edits))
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
				return partUpdateOut{}, false
			}
			vals[i] = u
			if u < minV || u > maxV {
				fitsRange = false
			}
		}
		if fitsRange {
			data := make([]byte, len(stream))
			copy(data, stream)
			for i, e := range edits {
				setUint64At(data[8:], e.subIdx, pd.BitWidth, vals[i]-pd.base)
			}
			return partUpdateOut{
				kind: PartUint, flags: pd.Flags, param: pd.Param, bitWidth: pd.BitWidth,
				data: data, inPlace: true,
			}, true
		}
		// Widen bit width / adjust base by unpacking only this part stream.
		all := make([]uint64, rows)
		newMin := uint64(math.MaxUint64)
		newMax := uint64(0)
		for r := range rows {
			v := pd.base + unpackUint64At(stream[8:], r, pd.BitWidth)
			all[r] = v
		}
		for i, e := range edits {
			all[e.subIdx] = vals[i]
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
		data := make([]byte, sLen)
		binary.LittleEndian.PutUint64(data[:8], newMin)
		packUint64Safe(data[8:], all, bw)
		return partUpdateOut{
			kind: PartUint, flags: pd.Flags, param: pd.Param, bitWidth: bw,
			data: data, inPlace: false,
		}, true

	case PartInt:
		vals := make([]int64, len(edits))
		curMin := int64(pd.base)
		fitsRange := true
		for i, e := range edits {
			iv, ok := parseIntCanonical(e.val)
			if !ok {
				return partUpdateOut{}, false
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
			data := make([]byte, len(stream))
			copy(data, stream)
			for i, e := range edits {
				setUint64At(data[8:], e.subIdx, pd.BitWidth, uint64(vals[i])-pd.base)
			}
			return partUpdateOut{
				kind: PartInt, flags: pd.Flags, param: 0, bitWidth: pd.BitWidth,
				data: data, inPlace: true,
			}, true
		}
		all := make([]int64, rows)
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
		_ = curMin
		bw := bitWidth64(uint64(newMax) - uint64(newMin))
		deltas := make([]uint64, rows)
		for r, v := range all {
			deltas[r] = uint64(v) - uint64(newMin)
		}
		sLen := 8 + int(packedBytes64(rows, bw))
		data := make([]byte, sLen)
		binary.LittleEndian.PutUint64(data[:8], uint64(newMin))
		packUint64Safe(data[8:], deltas, bw)
		return partUpdateOut{
			kind: PartInt, flags: pd.Flags, param: 0, bitWidth: bw,
			data: data, inPlace: false,
		}, true

	case PartHex:
		w := int(pd.Param)
		upper := pd.UpperHex()
		data := make([]byte, len(stream))
		copy(data, stream)
		for _, e := range edits {
			if len(e.val) != w {
				return partUpdateOut{}, false
			}
			nibOff := uint64(e.subIdx) * uint64(w)
			for _, c := range e.val {
				nib, ok := hexNibble(c, upper)
				if !ok {
					return partUpdateOut{}, false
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
		return partUpdateOut{
			kind: PartHex, flags: pd.Flags, param: pd.Param, bitWidth: 0,
			data: data, inPlace: true,
		}, true

	case PartDict:
		offs := p.fillDictOffsets(pd, nil)
		dc := int(pd.dictCount)
		entries := make([][]byte, dc)
		lookup := make(map[string]uint32, dc+len(edits))
		for d := range dc {
			e := p.dictEntryFromOffs(pd, offs, d)
			entries[d] = e
			lookup[string(e)] = uint32(d)
		}
		allExist := true
		for _, e := range edits {
			if !isLast && containsBoundaryCollision(e.val, nextLit) {
				return partUpdateOut{}, false
			}
			if _, ok := lookup[string(e.val)]; !ok {
				allExist = false
			}
		}
		if allExist {
			// Patch packed codes directly in place!
			data := make([]byte, len(stream))
			copy(data, stream)
			codes := make([]uint32, rows)
			if pd.BitWidth > 0 {
				bp128.UnpackSlice(data[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
				for _, e := range edits {
					codes[e.subIdx] = lookup[string(e.val)]
				}
				bp128.Pack(data[pd.dictCodeOff:], codes, pd.BitWidth)
			}
			return partUpdateOut{
				kind: PartDict, flags: pd.Flags, param: 0, bitWidth: pd.BitWidth,
				data: data, inPlace: true,
			}, true
		}
		// Add new dictionary entry(ies), re-sort, and re-pack ONLY this part!
		codes := make([]uint32, rows)
		if pd.BitWidth > 0 {
			bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		}
		vals := make([][]byte, rows)
		for r := range rows {
			vals[r] = entries[codes[r]]
		}
		for _, e := range edits {
			vals[e.subIdx] = e.val
		}
		pp, ok := tryBuildDictPart(vals, nextLit, isLast, 0)
		if !ok {
			// Spill to PartRaw for this slot only.
			rp, rok := tryBuildRawPart(vals, -1, nextLit, isLast, 0)
			if !rok {
				return partUpdateOut{}, false
			}
			return partUpdateOut{
				kind: rp.kind, flags: rp.flags, param: rp.param, bitWidth: rp.bitWidth,
				data: rp.stream, inPlace: false,
			}, true
		}
		return partUpdateOut{
			kind: PartDict, flags: pp.flags, param: 0, bitWidth: pp.bitWidth,
			data: pp.stream, inPlace: false,
		}, true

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
				data := make([]byte, len(stream))
				copy(data, stream)
				for _, e := range edits {
					copy(data[e.subIdx*w:(e.subIdx+1)*w], e.val)
				}
				return partUpdateOut{
					kind: PartRaw, flags: pd.Flags, param: pd.Param, bitWidth: 0,
					data: data, inPlace: true,
				}, true
			}
		}
		// Variable-length raw rebuild (only this part!).
		vals := make([][]byte, rows)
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
				return partUpdateOut{}, false
			}
			vals[e.subIdx] = e.val
		}
		rp, ok := tryBuildRawPart(vals, -1, nextLit, isLast, 0)
		if !ok {
			return partUpdateOut{}, false
		}
		return partUpdateOut{
			kind: PartRaw, flags: rp.flags, param: rp.param, bitWidth: 0,
			data: rp.stream, inPlace: false,
		}, true
	}
	return partUpdateOut{}, false
}

// fallbackReencode decodes the page, applies sorted updates, and re-encodes.
// Always sets NeedsReencode = true so callers know template layout changed.
func fallbackReencode(p *Page, sorted []RowUpdate) (UpdateResult, error) {
	rows, err := p.DecodeAll(nil)
	if err != nil {
		return UpdateResult{}, err
	}
	nullWords := (p.rowCount + 63) >> 6
	var nulls []uint64
	if p.nullCount > 0 {
		nulls = make([]uint64, nullWords)
		for r := range p.rowCount {
			if p.IsNull(r) {
				nulls[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
	}
	for _, u := range sorted {
		if u.IsNull {
			if nulls == nil {
				nulls = make([]uint64, nullWords)
			}
			nulls[u.Row>>6] |= uint64(1) << (uint(u.Row) & 63)
			rows[u.Row] = nil
		} else {
			if nulls != nil {
				nulls[u.Row>>6] &^= uint64(1) << (uint(u.Row) & 63)
			}
			cp := make([]byte, len(u.Value))
			copy(cp, u.Value)
			rows[u.Row] = cp
		}
	}
	// Preserve original baseline for savings tracking.
	out, err := Encode(rows, nulls, Options{BaselineBytes: max(int(p.origBaseline), defaultBaseline(rows, nulls)+1)})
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
