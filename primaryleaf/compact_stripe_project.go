package primaryleaf

import (
	"encoding/binary"
	"slices"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
)

// AppendKey appends the primary key at logical row to dst.
func (v *CompactPrimaryStripeView) AppendKey(dst []byte, row int) ([]byte, bool) {
	if v == nil {
		return dst, false
	}
	return v.key.AppendValue(dst, row)
}

// AppendValue appends the canonical JSON spelling of inline row to dst.
func (v *CompactPrimaryStripeView) AppendValue(dst []byte, row int) ([]byte, bool) {
	if v == nil || row < 0 || row >= v.rows || v.IsOverflow(row) {
		return dst, false
	}
	if v.shapeCount == 1 && len(v.overflow) == 0 {
		if v.hasUnion {
			return v.appendValueUnion(dst, 0, row)
		}
		return v.AppendValueOrdinal(dst, row, 0, row)
	}
	shape := v.RowShape(row)
	ordinal := v.ShapeOrdinal(row, shape)
	if v.hasUnion && v.IsUnionShape(shape) {
		return v.appendValueUnion(dst, shape, ordinal)
	}
	return v.AppendValueOrdinal(dst, row, shape, ordinal)
}

func (v *CompactPrimaryStripeView) appendValueUnion(dst []byte, shape, ordinal int) ([]byte, bool) {
	u, ok := v.UnionShapeEntry(shape)
	if !ok {
		return dst, false
	}
	return u.AppendValue(dst, ordinal, v.dict)
}

func (v *CompactPrimaryStripeView) valueLengthUnion(shape, ordinal int) (int, bool) {
	u, ok := v.UnionShapeEntry(shape)
	if !ok {
		return 0, false
	}
	return u.ValueLength(ordinal, v.dict)
}

// ValueLength returns the exact byte length AppendValue writes for inline row
// without copying. Overflow rows return false.
func (v *CompactPrimaryStripeView) ValueLength(row int) (int, bool) {
	if v == nil || row < 0 || row >= v.rows || v.IsOverflow(row) {
		return 0, false
	}
	shape := v.RowShape(row)
	if shape < 0 || shape >= v.shapeCount {
		return 0, false
	}
	if v.hasUnion && v.IsUnionShape(shape) {
		return v.valueLengthUnion(shape, v.ShapeOrdinal(row, shape))
	}
	entry, ok := v.ShapeEntry(shape)
	if !ok || entry.Rows < 0 {
		return 0, false
	}
	ordinal := v.ShapeOrdinal(row, shape)
	if ordinal < 0 || ordinal >= entry.Rows || len(entry.Template.Ends) < (entry.Template.Holes+1)*4 {
		return 0, false
	}
	return v.valueLengthEntry(entry, row, ordinal, v.HasVCC1())
}

func (v *CompactPrimaryStripeView) valueLengthEntry(
	entry compactprimary.ShapeView,
	row, ordinal int,
	hasVCC1 bool,
) (int, bool) {
	holes, ends, static := entry.Template.Holes, entry.Template.Ends, entry.Template.Static
	if len(ends) < (holes+1)*4 {
		return 0, false
	}
	var refInt [compactstream.VCCMaxRefHoles]int64
	var refDict [compactstream.VCCMaxRefHoles]uint32
	var refIntMask, refDictMask uint16
	length := 0
	previous := uint32(0)
	streamRaw := entry.StreamRaw
	for hole := range holes {
		end := binary.LittleEndian.Uint32(ends[hole*4:])
		if end < previous || uint64(end) > uint64(len(static)) {
			return 0, false
		}
		part := int(end - previous)
		if length > int(^uint(0)>>1)-part {
			return 0, false
		}
		length += part
		previous = end
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, v.dict)
		if !admitted {
			return 0, false
		}
		var ok bool
		if hasVCC1 {
			part, ok = compactprimary.VCC1HoleLength(stream, hole, row, ordinal, &refInt, &refDict, &refIntMask, &refDictMask)
		} else {
			part, _, ok = compactprimary.ProjectionValueLen(&stream, stream.ShapeCoordinate(row, ordinal))
		}
		if !ok || length > int(^uint(0)>>1)-part {
			return 0, false
		}
		length += part
		streamRaw = streamRaw[stream.Encoded():]
	}
	last := binary.LittleEndian.Uint32(ends[holes*4:])
	if last < previous || uint64(last) > uint64(len(static)) {
		return 0, false
	}
	part := int(last - previous)
	if length > int(^uint(0)>>1)-part {
		return 0, false
	}
	return length + part, true
}

// AppendValueOrdinal reconstructs a row when the caller has already tracked
// its shape-local ordinal.
func (v *CompactPrimaryStripeView) AppendValueOrdinal(
	dst []byte,
	row, shape, ordinal int,
) ([]byte, bool) {
	if v == nil || row < 0 || row >= v.rows || v.IsOverflow(row) ||
		shape < 0 || shape >= v.shapeCount {
		return dst, false
	}
	if v.hasUnion && v.IsUnionShape(shape) {
		return v.appendValueUnion(dst, shape, ordinal)
	}
	entry, ok := v.ShapeEntry(shape)
	if !ok || ordinal < 0 || ordinal >= entry.Rows {
		return dst, false
	}
	if v.HasVCC1() {
		return compactprimary.AppendValueOrdinalVCC1(dst, entry, row, ordinal)
	}
	start := len(dst)
	streamRaw := entry.StreamRaw
	previous := uint32(0)
	for hole := 0; hole < entry.Template.Holes; hole++ {
		end := binary.LittleEndian.Uint32(entry.Template.Ends[hole*4:])
		dst = append(dst, entry.Template.Static[previous:end]...)
		previous = end
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, v.dict)
		if !admitted {
			return dst[:start], false
		}
		dst, ok = stream.AppendValue(dst, stream.ShapeCoordinate(row, ordinal))
		if !ok {
			return dst[:start], false
		}
		streamRaw = streamRaw[stream.Encoded():]
	}
	return append(dst, entry.Template.Static[previous:]...), true
}

// AppendRawValue appends either canonical inline JSON or the encoded overflow
// PageRef descriptor for row.
func (v *CompactPrimaryStripeView) AppendRawValue(
	dst []byte, row int,
) (out []byte, overflow, ok bool) {
	if ref, found := v.OverflowRef(row); found {
		out = slices.Grow(dst, storeframe.PageRefSize)
		start := len(out)
		out = out[:start+storeframe.PageRefSize]
		storeframe.EncodePageRef(out[start:], ref)
		return out, true, true
	}
	out, ok = v.AppendValue(dst, row)
	return out, false, ok
}

// RenderRecordsInto materializes all rows of v into caller-owned records and
// heap slices, rebasing slice views if heap reallocates.
func (v *CompactPrimaryStripeView) RenderRecordsInto(
	records []CommonPrimaryLeafRecord,
	heap []byte,
) ([]CommonPrimaryLeafRecord, []byte, error) {
	if v == nil {
		return records[:0], heap[:0], ErrCommonPrimaryLeafFull
	}
	records = records[:0]
	heap = heap[:0]
	initialCap := cap(heap)
	for row := 0; row < v.rows; row++ {
		start := len(heap)
		var decoded bool
		heap, decoded = v.AppendKey(heap, row)
		if !decoded {
			return records, heap, ErrCommonPrimaryLeafCorrupt
		}
		keyEnd := len(heap)
		if !v.IsOverflow(row) {
			heap, decoded = v.AppendValue(heap, row)
			if !decoded {
				return records, heap, ErrCommonPrimaryLeafCorrupt
			}
		}
		end := len(heap)
		slot, ok := v.PostingSlot(row)
		if !ok && v.rows <= CommonPrimaryLeafWideSlots {
			return records, heap, ErrCommonPrimaryLeafCorrupt
		}
		value := CommonPrimaryLeafValue{Inline: heap[keyEnd:end:end]}
		if v.IsOverflow(row) {
			ref, found := v.OverflowRef(row)
			if !found {
				return records, heap, ErrCommonPrimaryLeafCorrupt
			}
			value = CommonPrimaryLeafValue{Overflow: ref}
		}
		stamp, _ := v.StampAt(row)
		records = append(records, CommonPrimaryLeafRecord{
			Key: heap[start:keyEnd:keyEnd], Value: value, Slot: slot,
			StampWall: stamp.Wall, StampLogical: stamp.Logical,
		})
	}
	if cap(heap) != initialCap {
		pos := 0
		for i := range records {
			rec := &records[i]
			end := pos + len(rec.Key)
			rec.Key = heap[pos:end:end]
			pos = end
			if rec.Value.Inline != nil {
				end = pos + len(rec.Value.Inline)
				rec.Value.Inline = heap[pos:end:end]
				pos = end
			}
		}
	}
	return records, heap, nil
}

func (v *CompactPrimaryStripeView) resolveShapeHoleStream(
	shape int,
	resolver *UnifiedHoleResolver,
) (entry compactprimary.ShapeView, stream compactstream.View, absent, ok bool) {
	entry, found := v.ShapeEntry(shape)
	if !found {
		return entry, stream, false, false
	}
	hole := resolver.ResolveTemplate(entry.Template.Holes, entry.Template.Ends, entry.Template.Static)
	if hole == UnifiedHoleAbsent {
		return entry, stream, true, true
	}
	stream, ok = compactprimary.StreamAtHole(entry.StreamRaw, v.dict, hole)
	return entry, stream, false, ok
}

func (v *CompactPrimaryStripeView) countResolvedShapes(
	resolver *UnifiedHoleResolver,
	fn func(shape int, stream compactstream.View) (int, bool),
) (matched int, ok bool) {
	if v == nil || v.hasUnion || resolver == nil || len(v.overflow) != 0 {
		return 0, false
	}
	for shape := 0; shape < v.shapeCount; shape++ {
		_, stream, absent, admitted := v.resolveShapeHoleStream(shape, resolver)
		if !admitted {
			return 0, false
		}
		if absent {
			continue
		}
		count, supported := fn(shape, stream)
		if !supported {
			return 0, false
		}
		matched += count
	}
	return matched, true
}

// CountResolvedDictionaryEqual evaluates exact scalar equality over dictionary
// streams after resolving the path once per shape.
func (v *CompactPrimaryStripeView) CountResolvedDictionaryEqual(
	resolver *UnifiedHoleResolver,
	needle []byte,
) (matched int, ok bool) {
	return v.countResolvedShapes(resolver, func(_ int, stream compactstream.View) (int, bool) {
		return stream.CountDictionaryEqual(needle)
	})
}

// CountResolvedSpellingEqual evaluates exact canonical-spelling equality over
// every compact scalar codec.
func (v *CompactPrimaryStripeView) CountResolvedSpellingEqual(
	resolver *UnifiedHoleResolver,
	needle, scratch []byte,
) (matched int, out []byte, ok bool) {
	matched, ok = v.countResolvedShapes(resolver, func(shape int, stream compactstream.View) (int, bool) {
		if stream.Kind() == compactstream.KindRankAffine {
			return compactstream.RankAffineShapeSpelling(v, stream, shape, needle), true
		}
		var count int
		var supported bool
		count, scratch, supported = stream.SpellingEqual(needle, scratch)
		return count, supported
	})
	if !ok {
		return 0, scratch, false
	}
	return matched, scratch, true
}

// CountResolvedIntegerEqual evaluates exact integer equality over FOR, delta,
// and rank-affine streams.
func (v *CompactPrimaryStripeView) CountResolvedIntegerEqual(
	resolver *UnifiedHoleResolver,
	needle int64,
) (matched int, ok bool) {
	return v.countResolvedShapes(resolver, func(shape int, stream compactstream.View) (int, bool) {
		if stream.Kind() == compactstream.KindRankAffine {
			return stream.RankAffineShapeEqual(v, shape, needle), stream.RankAffineIsNumber()
		}
		return stream.IntegerEqual(needle)
	})
}

// CountResolvedIntegerOrdered evaluates signed-integer ordering over eligible
// compact streams.
func (v *CompactPrimaryStripeView) CountResolvedIntegerOrdered(
	resolver *UnifiedHoleResolver,
	needle int64,
	op compactstream.UnifiedIntegerOrder,
) (matched int, ok bool) {
	return v.CountResolvedIntegerOrderedPrefix(resolver, needle, op, true)
}

// CountResolvedIntegerOrderedPrefix is CountResolvedIntegerOrdered with
// explicit control over bare PrefixInt stream eligibility.
func (v *CompactPrimaryStripeView) CountResolvedIntegerOrderedPrefix(
	resolver *UnifiedHoleResolver,
	needle int64,
	op compactstream.UnifiedIntegerOrder,
	allowPrefix bool,
) (matched int, ok bool) {
	if !compactstream.ValidUnifiedIntegerOrder(op) {
		return 0, false
	}
	return v.countResolvedShapes(resolver, func(shape int, stream compactstream.View) (int, bool) {
		if stream.Kind() == compactstream.KindRankAffine {
			return stream.RankAffineShapeOrdered(v, shape, needle, op)
		}
		if stream.Kind() == compactstream.KindFOR || (stream.Kind() == compactstream.KindPrefixInt && allowPrefix) {
			return stream.IntegerOrdered(needle, op)
		}
		return 0, false
	})
}

// CountResolvedIntegerInterval evaluates a normalized signed interval over
// eligible compact streams.
func (v *CompactPrimaryStripeView) CountResolvedIntegerInterval(
	resolver *UnifiedHoleResolver,
	interval compactstream.UnifiedIntegerInterval,
) (matched int, ok bool) {
	return v.CountResolvedIntegerIntervalPrefix(resolver, interval, true)
}

// CountResolvedIntegerIntervalPrefix is CountResolvedIntegerInterval with
// explicit control over bare PrefixInt stream eligibility.
func (v *CompactPrimaryStripeView) CountResolvedIntegerIntervalPrefix(
	resolver *UnifiedHoleResolver,
	interval compactstream.UnifiedIntegerInterval,
	allowPrefix bool,
) (matched int, ok bool) {
	return v.countResolvedShapes(resolver, func(shape int, stream compactstream.View) (int, bool) {
		if stream.Kind() == compactstream.KindRankAffine {
			return stream.RankAffineShapeInterval(v, shape, interval)
		}
		if stream.Kind() == compactstream.KindFOR || (stream.Kind() == compactstream.KindPrefixInt && allowPrefix) {
			return stream.IntegerInterval(interval)
		}
		return 0, false
	})
}

// UnifiedIntegerExtremaResult holds the atomic min/max integer extrema across a stripe.
type UnifiedIntegerExtremaResult struct {
	Min   int64
	Max   int64
	Found bool
}

// CountResolvedIntegerExtrema reduces one resolved path over eligible compact
// streams atomically across the stripe.
func (v *CompactPrimaryStripeView) CountResolvedIntegerExtrema(
	resolver *UnifiedHoleResolver,
) (result UnifiedIntegerExtremaResult, ok bool) {
	if v == nil || v.hasUnion || resolver == nil || len(v.overflow) != 0 {
		return UnifiedIntegerExtremaResult{}, false
	}
	for shape := 0; shape < v.shapeCount; shape++ {
		_, stream, absent, admitted := v.resolveShapeHoleStream(shape, resolver)
		if !admitted {
			return UnifiedIntegerExtremaResult{}, false
		}
		if absent {
			continue
		}
		var minimum, maximum int64
		var streamFound, supported bool
		if stream.Kind() == compactstream.KindRankAffine {
			minimum, maximum, streamFound, supported = stream.RankAffineShapeExtrema(v, shape)
		} else if stream.Kind() == compactstream.KindFOR || stream.Kind() == compactstream.KindPrefixInt {
			minimum, maximum, streamFound, supported = stream.CountIntegerExtrema()
		}
		if !supported {
			return UnifiedIntegerExtremaResult{}, false
		}
		if streamFound {
			if !result.Found || minimum < result.Min {
				result.Min = minimum
			}
			if !result.Found || maximum > result.Max {
				result.Max = maximum
			}
			result.Found = true
		}
	}
	return result, true
}

// CountResolvedNumberEqual evaluates exact JSON decimal equality over compact
// numeric streams.
func (v *CompactPrimaryStripeView) CountResolvedNumberEqual(
	resolver *UnifiedHoleResolver,
	needle []byte,
	needleInt int64,
	needleIsInt bool,
	scratch []byte,
	ids []uint64,
) (matched int, out []byte, outIDs []uint64, ok bool) {
	if v == nil || v.hasUnion || resolver == nil || len(v.overflow) != 0 {
		return 0, scratch, ids, false
	}
	for shape := 0; shape < v.shapeCount; shape++ {
		_, stream, absent, admitted := v.resolveShapeHoleStream(shape, resolver)
		if !admitted {
			return 0, scratch, ids, false
		}
		if absent {
			continue
		}
		var count int
		if stream.Kind() == compactstream.KindRankAffine {
			ok = stream.RankAffineIsNumber()
			if needleIsInt {
				count = stream.RankAffineShapeEqual(v, shape, needleInt)
			}
		} else {
			count, scratch, ids, ok = stream.NumberEqual(
				needle, needleInt, needleIsInt, scratch, ids,
			)
		}
		if !ok {
			return 0, scratch, ids, false
		}
		matched += count
	}
	return matched, scratch, ids, true
}

// AppendResolvedHole appends one scalar hole without reconstructing the document.
func (v *CompactPrimaryStripeView) AppendResolvedHole(
	dst []byte,
	row int,
	resolver *UnifiedHoleResolver,
) (out []byte, found, supported bool) {
	if v == nil || resolver == nil || row < 0 || row >= v.rows {
		return dst, false, false
	}
	shape := v.RowShape(row)
	_, stream, absent, admitted := v.resolveShapeHoleStream(shape, resolver)
	if !admitted {
		return dst, false, false
	}
	if absent {
		return dst, false, true
	}
	ordinal := v.ShapeOrdinal(row, shape)
	out, ok := stream.AppendValue(dst, stream.ShapeCoordinate(row, ordinal))
	return out, ok, ok
}

// CompactScalarColumn reads the scalar at one path from every row of a single-shape leaf.
type CompactScalarColumn struct {
	stream compactstream.View
	refs   *CompactColumnRefs
	absent bool
}

// CompactColumnRefs holds reference streams shared by columns of the same leaf.
type CompactColumnRefs struct {
	streams [compactstream.VCCMaxRefHoles]compactstream.View
	count   int
}

// OpenScalarColumn prepares the column at resolver's path on a single-shape,
// non-union, non-overflow leaf.
func (v *CompactPrimaryStripeView) OpenScalarColumn(
	resolver *UnifiedHoleResolver, refs *CompactColumnRefs,
) (column CompactScalarColumn, ok bool) {
	if v == nil || v.hasUnion || v.shapeCount != 1 || len(v.overflow) != 0 {
		return column, false
	}
	entry, stream, absent, admitted := v.resolveShapeHoleStream(0, resolver)
	if !admitted {
		return column, false
	}
	if absent {
		return CompactScalarColumn{absent: true}, true
	}
	column.stream = stream
	if stream.Kind() == compactstream.KindCrossDelta || stream.Kind() == compactstream.KindCrossFD {
		if refs == nil {
			return column, false
		}
		column.refs = refs
		return column, compactprimary.LoadVCC1RefStreams(entry, v.rows, &refs.streams, &refs.count)
	}
	return column, true
}

// Absent reports that no row has a value at the column's path.
func (c *CompactScalarColumn) Absent() bool { return c.absent }

// AppendValue appends the JSON spelling of row's value to dst.
func (c *CompactScalarColumn) AppendValue(dst []byte, row int) ([]byte, bool) {
	if c.refs == nil {
		return c.stream.AppendValue(dst, row)
	}
	if c.stream.Kind() == compactstream.KindCrossFD {
		id, ok := compactprimary.DecodeCrossFDValueIDAt(&c.stream, &c.refs.streams, c.refs.count, row)
		if !ok {
			return dst, false
		}
		value, ok := c.stream.DictionaryEntry(id)
		return append(dst, value...), ok
	}
	value, isDate, ok := compactprimary.DecodeCrossDeltaValueAt(&c.stream, &c.refs.streams, c.refs.count, row)
	if !ok {
		return dst, false
	}
	if isDate {
		return compactstream.AppendCompactDate(dst, int32(value)), true
	}
	return AppendCanonicalInt(dst, value), true
}

// ResolveHoles resolves resolver against every shape in v.
func (v *CompactPrimaryStripeView) ResolveHoles(
	dst []int,
	resolver *UnifiedHoleResolver,
) ([]int, bool) {
	if v == nil || v.hasUnion || resolver == nil {
		return dst, false
	}
	mark := len(dst)
	for shape := 0; shape < v.shapeCount; shape++ {
		entry, ok := v.ShapeEntry(shape)
		if !ok {
			return dst[:mark], false
		}
		dst = append(dst, resolver.ResolveTemplate(entry.Template.Holes, entry.Template.Ends, entry.Template.Static))
	}
	return dst, true
}
