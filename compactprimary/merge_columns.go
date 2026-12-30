package compactprimary

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/tabledict"
)

// Constants controlling when a merge reuses an existing column codec instead of
// running a full codec search.
const (
	// KeptCodecSlack allows a kept column up to 1/32 (+16 bytes/row) growth
	// before triggering a full codec re-search.
	KeptCodecSlack = 32
	// KeptCodecSearchShift forces a periodic full re-search on roughly 1 in 16
	// merges using a hash of (generation, bucket).
	KeptCodecSearchShift = 60
	// KeptCodecMinRows skips codec-keeping on small stripes where a full search
	// is negligible.
	KeptCodecMinRows = 64
	// InplaceLongDictEntry is the byte threshold above which a replaced or
	// deleted dictionary entry triggers dictionary rebuilding to reclaim space.
	InplaceLongDictEntry = 32
)

// TokenSpan addresses a byte range [Start, End) inside a shared token heap.
type TokenSpan struct {
	Start uint32
	End   uint32
}

// MergeScratchCapacityBytes reports the total slice backing capacity in bytes
// retained by a merge scratch buffer. recordSize is typically
// unsafe.Sizeof(Record{}).
func MergeScratchCapacityBytes(
	recordCap int,
	recordSize uintptr,
	sourceCap, firstCap, mappedCap, keyEndsCap int,
	shapeOfCap, ordinalCap, keysCap int,
) uint64 {
	return uint64(recordCap)*uint64(recordSize) +
		uint64(sourceCap+firstCap+mappedCap+keyEndsCap)*4 +
		uint64(shapeOfCap+ordinalCap)*2 +
		uint64(keysCap)
}

// ShouldKeepCodecs reports whether a merge may attempt per-column codec reuse
// for the given stripe and header coordinates.
func ShouldKeepCodecs(
	keep, opaqueValues bool,
	shapeCount int,
	hasUnion, hasOverflow bool,
	mergedRows, baseRows int,
	generation uint64,
	bucket uint32,
) bool {
	return keep && !opaqueValues && shapeCount == 1 && !hasUnion && !hasOverflow &&
		mergedRows >= KeptCodecMinRows && baseRows >= KeptCodecMinRows &&
		(generation*0x9e3779b97f4a7c15^uint64(bucket)*0xd6e8feb86659fd93)>>KeptCodecSearchShift != 0
}

// HasSparseSingletons reports whether rowShapes contains at least 4 distinct
// shapes occurring exactly once, qualifying the stripe for union-template
// encoding.
func HasSparseSingletons(shapeCount int, rowShapes []int32) bool {
	if shapeCount < 2 {
		return false
	}
	var buf [64]int
	var counts []int
	if shapeCount <= len(buf) {
		counts = buf[:shapeCount]
	} else {
		counts = make([]int, shapeCount)
	}
	for _, s := range rowShapes {
		if s >= 0 && int(s) < len(counts) {
			counts[s]++
		}
	}
	singletons := 0
	for _, c := range counts {
		if c == 1 {
			singletons++
			if singletons >= 4 {
				return true
			}
		}
	}
	return false
}

// KeptCodecSuits reports whether candidate takes roughly as much space per row
// as stored within KeptCodecSlack.
func KeptCodecSuits(stored compactstream.View, candidate compactstream.Encoding) bool {
	return uint64(candidate.EncodedBytes())*uint64(stored.Count())*KeptCodecSlack <=
		uint64(stored.Encoded())*uint64(candidate.Count())*(KeptCodecSlack+1)+uint64(16*stored.Count()*KeptCodecSlack)
}

// KeepsColumn reports whether a replacement-only merge leaves every value in
// stored identical to changedVal(at).
func KeepsColumn(
	stored *compactstream.View,
	source []int32,
	replaces bool,
	scratch []byte,
	changedVal func(at int) []byte,
) (newScratch []byte, keep bool) {
	if !replaces || stored == nil || stored.Kind() == compactstream.KindDictFSST || changedVal == nil {
		return scratch, false
	}
	for at, src := range source {
		if src >= 0 {
			continue
		}
		var ok bool
		if scratch, ok = stored.AppendValue(scratch[:0], at); !ok || !bytes.Equal(scratch, changedVal(at)) {
			return scratch, false
		}
	}
	return scratch, true
}

// OverwriteBits masks out the existing width-bit field at bit before writing
// value (unlike compactstream.CompactPutBits, which assumes zeroed memory).
func OverwriteBits(dst []byte, bit, width int, value uint64) {
	if width <= 0 {
		return
	}
	byteAt := bit >> 3
	shift := uint(bit & 7)
	n := len(dst)
	if byteAt+8 <= n && int(shift)+width <= 64 {
		var mask uint64
		if width == 64 {
			mask = ^uint64(0)
		} else {
			mask = ((uint64(1) << uint(width)) - 1) << shift
		}
		v := (binary.LittleEndian.Uint64(dst[byteAt:]) &^ mask) | ((value << shift) & mask)
		binary.LittleEndian.PutUint64(dst[byteAt:], v)
		return
	}
	if byteAt+4 <= n && int(shift)+width <= 32 {
		var mask uint32
		if width == 32 {
			mask = ^uint32(0)
		} else {
			mask = ((uint32(1) << uint(width)) - 1) << shift
		}
		v := (binary.LittleEndian.Uint32(dst[byteAt:]) &^ mask) | ((uint32(value) << shift) & mask)
		binary.LittleEndian.PutUint32(dst[byteAt:], v)
		return
	}
	if byteAt+2 <= n && int(shift)+width <= 16 {
		mask := uint16(((uint32(1) << uint(width)) - 1) << shift)
		v := (binary.LittleEndian.Uint16(dst[byteAt:]) &^ mask) | ((uint16(value) << shift) & mask)
		binary.LittleEndian.PutUint16(dst[byteAt:], v)
		return
	}
	if byteAt < n && int(shift)+width <= 8 {
		mask := byte(((uint16(1) << uint(width)) - 1) << shift)
		dst[byteAt] = (dst[byteAt] &^ mask) | ((byte(value) << shift) & mask)
		return
	}
	val := value
	rem := width
	for rem > 0 {
		bitsHere := min(8-int(shift), rem)
		byteMask := byte(((uint16(1) << uint(bitsHere)) - 1) << shift)
		dst[byteAt] = (dst[byteAt] &^ byteMask) | ((byte(val) << shift) & byteMask)
		val >>= uint(bitsHere)
		rem -= bitsHere
		byteAt++
		shift = 0
	}
}

// FindDictionaryID searches a sorted dictionary stream for needle, using linear
// scan for small dictionaries (<= 16 entries) and binary search otherwise.
func FindDictionaryID(stream *compactstream.View, needle []byte) (int, bool) {
	if stream == nil {
		return 0, false
	}
	n := stream.DictCount()
	if n <= 16 {
		for id := 0; id < n; id++ {
			entry, ok := stream.DictionaryEntry(id)
			if !ok {
				return 0, false
			}
			if bytes.Equal(entry, needle) {
				return id, true
			}
		}
		return 0, false
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		entry, ok := stream.DictionaryEntry(mid)
		if !ok {
			return 0, false
		}
		cmp := bytes.Compare(entry, needle)
		if cmp == 0 {
			return mid, true
		}
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return 0, false
}

// DecodeMergeColumn decodes one stored stream into every holes-th element of
// spans, appending decoded spellings to heap.
// For KindRankAffine streams, geom and shape select the physical leaf rows
// belonging to the shape. For KindCrossDelta/KindCrossFD, shapeStreamRaw and
// dict are used to resolve the referenced prior hole.
func DecodeMergeColumn(
	heap []byte,
	geom *StripeShapeGeometry,
	shapeStreamRaw []byte,
	dict *tabledict.TableDict,
	stream *compactstream.View,
	shape, hole, rows, holes int,
	spans []TokenSpan,
) ([]byte, error) {
	if stream == nil || holes <= 0 || len(spans) < rows*holes-holes+1 && rows > 0 {
		return heap, ErrCorrupt
	}
	if stream.Kind() == compactstream.KindCrossDelta || stream.Kind() == compactstream.KindCrossFD {
		return DecodeMergeColumnVCC1(heap, shapeStreamRaw, dict, stream, hole, rows, holes, spans)
	}
	var state compactstream.SeqState
	state.SetNext(-1)
	if stream.Kind() == compactstream.KindRankAffine {
		if geom == nil {
			return heap, ErrCorrupt
		}
		at := 0
		for row := range geom.Rows {
			if geom.IsOverflow(row) || geom.RowShape(row) != shape {
				continue
			}
			if at*holes >= len(spans) {
				return heap, ErrCorrupt
			}
			start := len(heap)
			var ok bool
			if heap, ok = state.AppendRankAffine(heap, stream, row); !ok {
				return heap, ErrCorrupt
			}
			spans[at*holes] = TokenSpan{Start: uint32(start), End: uint32(len(heap))}
			at++
		}
		if at != rows {
			return heap, ErrCorrupt
		}
		return heap, nil
	}
	for row := range rows {
		start := len(heap)
		var ok bool
		if heap, ok = state.AppendValue(heap, stream, row); !ok {
			return heap, ErrCorrupt
		}
		spans[row*holes] = TokenSpan{Start: uint32(start), End: uint32(len(heap))}
	}
	return heap, nil
}

// DecodeMergeColumnVCC1 decodes a cross-column delta or FD stream into every
// holes-th element of spans by resolving its referenced prior hole.
func DecodeMergeColumnVCC1(
	heap []byte,
	shapeStreamRaw []byte,
	dict *tabledict.TableDict,
	stream *compactstream.View,
	hole, rows, holes int,
	spans []TokenSpan,
) ([]byte, error) {
	if stream == nil || holes <= 0 || (rows > 0 && len(spans) < (rows-1)*holes+1) {
		return heap, ErrCorrupt
	}
	isDelta := stream.Kind() == compactstream.KindCrossDelta
	minHdr := compactstream.VCCCrossFDHeaderBytes
	if isDelta {
		minHdr = compactstream.VCCCrossDeltaHeaderBytes
	}
	data := stream.Data()
	if len(data) < minHdr {
		return heap, ErrCorrupt
	}
	refHole := int(binary.LittleEndian.Uint16(data[0:]))
	refStream, ok := StreamAtHole(shapeStreamRaw, dict, refHole)
	if !ok {
		return heap, ErrCorrupt
	}
	if isDelta && !stream.ValidateCrossDeltaRef(hole, &refStream) ||
		!isDelta && !stream.ValidateCrossFDRef(hole, &refStream) {
		return heap, ErrCorrupt
	}
	for row := range rows {
		start := len(heap)
		var decOK bool
		if isDelta {
			if refVal, rok := refStream.VCCIntAt(row); rok {
				heap, decOK = stream.AppendCrossDeltaAt(heap, row, refVal)
			}
		} else {
			if refID, rok := refStream.VCCDictIDAt(row); rok {
				heap, decOK = stream.AppendCrossFDAt(heap, row, refID)
			}
		}
		if !decOK {
			return heap, ErrCorrupt
		}
		spans[row*holes] = TokenSpan{Start: uint32(start), End: uint32(len(heap))}
	}
	return heap, nil
}

// KeepIntegers re-encodes a FOR, Delta, or DeltaPack column using the same
// codec kind while copying unchanged integer runs directly without ASCII
// formatting or reparsing.
func KeepIntegers(
	sc *compactstream.Scratch,
	stored *compactstream.View,
	source []int32,
	replaces bool,
	dstInts, srcInts []int64,
	changedVal func(at int) []byte,
) (enc compactstream.Encoding, outDst, outSrc []int64, ok bool) {
	if sc == nil || stored == nil || changedVal == nil {
		return compactstream.Encoding{}, dstInts, srcInts, false
	}
	srcEnc := compactstream.NewEncoding(stored.Kind(), stored.Width(), stored.Count(), stored.Data(), nil)
	if replaces && len(source) == stored.Count() {
		dstInts = slices.Grow(dstInts[:0], stored.Count())[:stored.Count()]
		if !compactstream.DecodeStreamIntValuesInto(dstInts, srcEnc) {
			return compactstream.Encoding{}, dstInts, srcInts, false
		}
		for at, src := range source {
			if src < 0 {
				var valid bool
				if dstInts[at], valid = CanonicalInt64Value(changedVal(at)); !valid {
					return compactstream.Encoding{}, dstInts, srcInts, false
				}
			}
		}
	} else {
		srcInts = slices.Grow(srcInts[:0], stored.Count())[:stored.Count()]
		if !compactstream.DecodeStreamIntValuesInto(srcInts, srcEnc) {
			return compactstream.Encoding{}, dstInts, srcInts, false
		}
		dstInts = slices.Grow(dstInts[:0], len(source))[:len(source)]
		for at := 0; at < len(source); {
			src := source[at]
			if src < 0 {
				var valid bool
				if dstInts[at], valid = CanonicalInt64Value(changedVal(at)); !valid {
					return compactstream.Encoding{}, dstInts, srcInts, false
				}
				at++
				continue
			}
			end := at + 1
			for end < len(source) && source[end] == src+int32(end-at) {
				end++
			}
			copy(dstInts[at:end], srcInts[src:int(src)+end-at])
			at = end
		}
	}
	switch stored.Kind() {
	case compactstream.KindFOR:
		return sc.EncodeFOR(3, dstInts), dstInts, srcInts, true
	case compactstream.KindDelta:
		return sc.EncodeDelta(3, dstInts), dstInts, srcInts, true
	case compactstream.KindDeltaPack:
		return sc.EncodeDeltaPack(3, dstInts), dstInts, srcInts, true
	default:
		return compactstream.Encoding{}, dstInts, srcInts, false
	}
}

// KeepDates re-encodes a date column by copying unchanged day ordinals directly
// without rendering or reparsing YYYY-MM-DD strings.
func KeepDates(
	sc *compactstream.Scratch,
	stored *compactstream.View,
	source []int32,
	dstDates []int32,
	changedVal func(at int) []byte,
) (enc compactstream.Encoding, outDates []int32, ok bool) {
	if sc == nil || stored == nil || changedVal == nil {
		return compactstream.Encoding{}, dstDates, false
	}
	data := stored.Data()
	w := int(stored.Width())
	if len(data) < 4 || w > 32 {
		return compactstream.Encoding{}, dstDates, false
	}
	base, packed := int32(binary.LittleEndian.Uint32(data)), data[4:]
	dstDates = slices.Grow(dstDates[:0], len(source))[:len(source)]
	for at, src := range source {
		if src < 0 {
			var valid bool
			if dstDates[at], valid = compactstream.DateOrdinal(changedVal(at)); !valid {
				return compactstream.Encoding{}, dstDates, false
			}
			continue
		}
		if w == 0 {
			dstDates[at] = base
		} else {
			dstDates[at] = base + int32(compactstream.ReadBits(packed, int(src)*w, w))
		}
	}
	return sc.EncodeDate(3, dstDates), dstDates, true
}

// KeepDictionary rewrites a dictionary column directly when every changed row
// already exists in stored's dictionary and no long entry would be stranded.
func KeepDictionary(
	stored *compactstream.View,
	source []int32,
	replaces bool,
	dictBuf [][]byte,
	dataBuf []byte,
	idsBuf []uint32,
	changedVal func(at int) []byte,
) (enc compactstream.Encoding, outDict [][]byte, outData []byte, outIDs []uint32, ok bool) {
	if stored == nil || changedVal == nil || stored.DictCount() <= 0 || stored.DictCount() > math.MaxUint16 {
		return compactstream.Encoding{}, dictBuf, dataBuf, idsBuf, false
	}
	w := int(stored.Width())
	if w == 0 {
		entry, valid := stored.DictionaryEntry(0)
		if !valid {
			return compactstream.Encoding{}, dictBuf, dataBuf, idsBuf, false
		}
		for at, src := range source {
			if src < 0 && !bytes.Equal(changedVal(at), entry) {
				return compactstream.Encoding{}, dictBuf, dataBuf, idsBuf, false
			}
		}
		dictBuf = append(dictBuf[:0], entry)
		dataBuf = dataBuf[:0]
		return compactstream.NewEncoding(compactstream.KindDictionary, 0, len(source), nil, dictBuf), dictBuf, dataBuf, idsBuf, true
	}
	storedData := stored.Data()
	ids := idsBuf[:0]
	for at, src := range source {
		if src >= 0 {
			continue
		}
		id, found := FindDictionaryID(stored, changedVal(at))
		if !found {
			return compactstream.Encoding{}, dictBuf, dataBuf, ids, false
		}
		if replaces && at < stored.Count() {
			oldID := int(compactstream.ReadBits(storedData, at*w, w))
			if oldID != id {
				if entry, valid := stored.DictionaryEntry(oldID); valid && len(entry) >= InplaceLongDictEntry {
					return compactstream.Encoding{}, dictBuf, dataBuf, ids, false
				}
			}
		}
		ids = append(ids, uint32(id))
	}
	dictCount := stored.DictCount()
	dictDir := stored.DictDir()
	dictData := stored.DictData()
	dictBuf = slices.Grow(dictBuf[:0], dictCount)[:dictCount]
	start := uint32(0)
	for id := range dictCount {
		end := uint32(binary.LittleEndian.Uint16(dictDir[id*2:]))
		if !replaces && end-start >= InplaceLongDictEntry {
			return compactstream.Encoding{}, dictBuf, dataBuf, ids, false
		}
		dictBuf[id] = dictData[start:end:end]
		start = end
	}
	dataBytes := (len(source)*w + 7) / 8
	dataBuf = slices.Grow(dataBuf[:0], dataBytes)[:dataBytes]
	changedIdx := 0
	if replaces && len(source) == stored.Count() && len(dataBuf) == len(storedData) {
		copy(dataBuf, storedData)
		for at, src := range source {
			if src < 0 {
				OverwriteBits(dataBuf, at*w, w, uint64(ids[changedIdx]))
				changedIdx++
			}
		}
	} else {
		clear(dataBuf)
		if w == 8 {
			for at := 0; at < len(source); {
				src := source[at]
				if src < 0 {
					dataBuf[at] = byte(ids[changedIdx])
					changedIdx++
					at++
					continue
				}
				end := at + 1
				for end < len(source) && source[end] == src+int32(end-at) {
					end++
				}
				copy(dataBuf[at:end], storedData[src:int(src)+end-at])
				at = end
			}
		} else {
			for at, src := range source {
				if src < 0 {
					compactstream.CompactPutBits(dataBuf, at*w, w, uint64(ids[changedIdx]))
					changedIdx++
					continue
				}
				compactstream.CompactPutBits(dataBuf, at*w, w, compactstream.ReadBits(storedData, int(src)*w, w))
			}
		}
	}
	return compactstream.NewEncoding(compactstream.KindDictionary, stored.Width(), len(source), dataBuf, dictBuf), dictBuf, dataBuf, ids, true
}

// SpellDictionary appends stored's distinct dictionary spellings to heap once
// and updates spans for every row in stored to reference them.
func SpellDictionary(
	heap []byte,
	stored *compactstream.View,
	hole, holes int,
	spans []TokenSpan,
	idsBuf []uint32,
) ([]byte, []uint32, bool) {
	if stored == nil || stored.Kind() != compactstream.KindDictionary || stored.DictCount() <= 0 ||
		holes <= 0 || (stored.Count() > 0 && len(spans) < (stored.Count()-1)*holes+hole+1) {
		return heap, idsBuf, false
	}
	count := stored.Count()
	idsBuf = slices.Grow(idsBuf[:0], count)[:count]
	w := int(stored.Width())
	data := stored.Data()
	for row := range count {
		if w == 0 {
			idsBuf[row] = 0
		} else {
			idsBuf[row] = uint32(compactstream.ReadBits(data, row*w, w))
		}
	}
	base := uint32(len(heap))
	heap = append(heap, stored.DictData()...)
	dictCount := stored.DictCount()
	dictDir := stored.DictDir()
	for row, id := range idsBuf {
		if int(id) >= dictCount {
			return heap, idsBuf, false
		}
		start := uint32(0)
		if id != 0 {
			start = uint32(binary.LittleEndian.Uint16(dictDir[(id-1)*2:]))
		}
		end := uint32(binary.LittleEndian.Uint16(dictDir[id*2:]))
		spans[row*holes+hole] = TokenSpan{Start: base + start, End: base + end}
	}
	return heap, idsBuf, true
}

// KeepFSST copies compressed FSST strings for unchanged rows in contiguous runs
// and compresses changed rows using stored's existing symbol table.
func KeepFSST(
	dst []byte,
	fsstSc *structuralfsst.Scratch,
	stored *compactstream.View,
	source []int32,
	changedVal func(at int) []byte,
) (enc compactstream.Encoding, outDst []byte, ok bool) {
	if stored == nil || fsstSc == nil || changedVal == nil {
		return compactstream.Encoding{}, dst, false
	}
	raw := stored.Data()
	if len(raw) < structuralfsst.HeaderLen || structuralfsst.StructuralKind(raw[3]) != structuralfsst.StructuralFSST {
		return compactstream.Encoding{}, dst, false
	}
	table, _, _, offsets, data, handled, err := structuralfsst.ParseDecoderHeader(raw[structuralfsst.HeaderLen:], stored.Count())
	if !handled || err != nil || len(table) == 0 {
		return compactstream.Encoding{}, dst, false
	}
	compLens := fsstSc.GrowCompLens(len(source))
	compressed := fsstSc.CompBuf()[:0]
	encTable := fsstSc.Table()
	parsed := false
	from, to, next := 0, 0, 0
	for at, src := range source {
		if src < 0 {
			value := changedVal(at)
			if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
				return compactstream.Encoding{}, dst, false
			}
			if !parsed && !encTable.ParseFromBody(raw) {
				return compactstream.Encoding{}, dst, false
			}
			parsed = true
			compressed = append(compressed, data[from:to]...)
			from = to
			start := len(compressed)
			compressed = encTable.EncodeRow(compressed, value[1:len(value)-1])
			compLens[at] = len(compressed) - start
			continue
		}
		skipped := to
		for ; next < int(src); next++ {
			skipped += offsets.RowLen(next)
		}
		if skipped != to {
			compressed = append(compressed, data[from:to]...)
			from = skipped
		}
		length := offsets.RowLen(next)
		next++
		to = skipped + length
		if to > len(data) {
			return compactstream.Encoding{}, dst, false
		}
		compLens[at] = length
	}
	compressed = append(compressed, data[from:to]...)
	fsstSc.SetCompBuf(compressed)
	dst = structuralfsst.AppendHeader(dst[:0], structuralfsst.StructuralFSST, len(source))
	dst = append(dst, table...)
	dst = structuralfsst.EncodeOffsetsFromLens(dst, compLens)
	dst = append(dst, compressed...)
	if len(dst) > math.MaxUint16 {
		return compactstream.Encoding{}, dst, false
	}
	return compactstream.NewEncoding(compactstream.KindStructural, 0, len(source), dst, nil), dst, true
}

// EncodeStreamAs encodes values using one specific compactstream codec kind.
func EncodeStreamAs(
	sc *compactstream.Scratch,
	kind uint8,
	values [][]byte,
	ranks []uint16,
	leafRows int,
) (compactstream.Encoding, bool) {
	if sc == nil {
		return compactstream.Encoding{}, false
	}
	switch kind {
	case compactstream.KindDictionary:
		if sc.MeasureDictionary(values) < 0 {
			return compactstream.Encoding{}, false
		}
		return sc.FinishDictionary(values), true
	case compactstream.KindFront:
		return sc.EncodeFront(0, values), true
	case compactstream.KindAlphabet:
		return sc.EncodeAlphabet(0, values, math.MaxInt)
	case compactstream.KindPrefixInt:
		return sc.EncodePrefixIntShape(0, values, ranks, leafRows)
	default:
		return compactstream.Encoding{}, false
	}
}
