package primaryleaf

import (
	"bytes"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
)

// UnifiedProjectionMaxShapes is the largest shape set admitted by the bounded
// projection lane.
const UnifiedProjectionMaxShapes = compactprimary.ProjectionMaxShapes

// UnifiedProjectionFieldKind aliases compactprimary.ProjectionFieldKind.
type UnifiedProjectionFieldKind = compactprimary.ProjectionFieldKind

const (
	UnifiedProjectionFieldJSON         = compactprimary.ProjectionFieldJSON
	UnifiedProjectionFieldBorrowedJSON = compactprimary.ProjectionFieldBorrowedJSON
	UnifiedProjectionFieldInteger      = compactprimary.ProjectionFieldInteger
	UnifiedProjectionFieldMissing      = compactprimary.ProjectionFieldMissing
)

// UnifiedProjectionField aliases compactprimary.ProjectionField.
type UnifiedProjectionField = compactprimary.ProjectionField

// UnifiedProjectionShapeWorkspace aliases compactprimary.ProjectionShapeWorkspace.
type UnifiedProjectionShapeWorkspace = compactprimary.ProjectionShapeWorkspace

// UnifiedProjectionStreamWorkspace aliases compactprimary.ProjectionStreamWorkspace.
type UnifiedProjectionStreamWorkspace = compactprimary.ProjectionStreamWorkspace

// PrepareProjectionShape resolves all requested RFC 6901 paths against shape
// (standard, raw, or union) before any row callback runs.
func (v *CompactPrimaryStripeView) PrepareProjectionShape(
	shape int,
	resolvers []UnifiedHoleResolver,
	meta *UnifiedProjectionShapeWorkspace,
	streams []UnifiedProjectionStreamWorkspace,
	keyScratch []byte,
) bool {
	if v == nil || meta == nil || shape < 0 || shape >= v.shapeCount ||
		len(streams) < len(resolvers) {
		return false
	}
	if v.IsUnionShape(shape) {
		return v.prepareUnionProjectionShape(shape, resolvers, meta, streams, keyScratch)
	}
	entry, ok := v.ShapeEntry(shape)
	if !ok || entry.Rows < 0 {
		meta.Unsupported = true
		return false
	}
	meta.Rows = entry.Rows
	meta.Start = 0
	meta.Unsupported = false
	meta.Union = false
	meta.Raw = false
	if entry.Template.Holes == 1 && len(entry.Template.Static) == 0 {
		stream, ok := compactprimary.ProjectionStreamAt(entry, 0, v.rows)
		if !ok {
			meta.Unsupported = true
			return false
		}
		meta.Raw = true
		for field := range resolvers {
			if len(resolvers[field].segments) == 0 {
				meta.Unsupported = true
				return false
			}
			streams[field].Hole = 0
			streams[field].View = stream
			streams[field].State = compactprimary.ProjectionSequentialState{Next: -1}
		}
		return true
	}
	var skeleton [1024]byte
	var tape [128]vibejson.IndexEntry
	filled, index, ok := BuildBoundedTemplateIndex(entry.Template, keyScratch, skeleton[:], tape[:])
	if !ok {
		meta.Unsupported = true
		return false
	}
	if !ResolveCompactProjectionFieldsLast(filled, index, resolvers, keyScratch, streams) {
		meta.Unsupported = true
		return false
	}
	for field := range resolvers {
		hole := streams[field].Hole
		if hole == UnifiedHoleAbsent || hole < 0 {
			streams[field].View = compactstream.View{}
			continue
		}
		stream, ok := compactprimary.ProjectionStreamAt(entry, hole, v.rows)
		if !ok {
			streams[field].Hole = UnifiedHoleContainer
			streams[field].View = compactstream.View{}
			continue
		}
		streams[field].View = stream
	}
	return true
}

func (v *CompactPrimaryStripeView) prepareUnionProjectionShape(
	shape int,
	resolvers []UnifiedHoleResolver,
	meta *UnifiedProjectionShapeWorkspace,
	streams []UnifiedProjectionStreamWorkspace,
	keyScratch []byte,
) bool {
	u, ok := v.UnionShapeEntry(shape)
	if !ok || u.Rows < 0 || len(resolvers) == 0 || len(streams) < len(resolvers) {
		meta.Unsupported = true
		return false
	}
	meta.Rows = u.Rows
	meta.Start = 0
	meta.Unsupported = false
	meta.Union = true
	meta.Raw = false
	var segStack [16][]byte
	var specStack [16]compactprimary.UnionProjectionFieldSpec
	var firstSegs [][]byte
	var specs []compactprimary.UnionProjectionFieldSpec
	if len(resolvers) <= len(segStack) {
		firstSegs = segStack[:len(resolvers)]
		specs = specStack[:len(resolvers)]
	} else {
		firstSegs = make([][]byte, len(resolvers))
		specs = make([]compactprimary.UnionProjectionFieldSpec, len(resolvers))
	}
	for field := range resolvers {
		if resolvers[field].SegmentCount() == 0 {
			meta.Unsupported = true
			return false
		}
		firstSegs[field] = resolvers[field].Segment(0)
	}
	if _, ok = compactprimary.PrepareUnionProjectionColumns(&u, v.dict, firstSegs, specs, keyScratch[:0]); !ok {
		meta.Unsupported = true
		return false
	}
	for field := range resolvers {
		streams[field].Hole = specs[field].Hole
		if specs[field].Hole >= 0 {
			streams[field].View = specs[field].Stream
		} else {
			streams[field].View = compactstream.View{}
		}
		streams[field].State = compactprimary.ProjectionSequentialState{Next: -1}
	}
	return true
}

// BuildBoundedTemplateIndex fills entry into skeleton, builds its structural
// tape into tape, and rejects escaped keys that exceed cap(keyScratch).
func BuildBoundedTemplateIndex(
	entry compactprimary.TemplateView,
	keyScratch, skeleton []byte,
	tape []vibejson.IndexEntry,
) ([]byte, vibejson.Index, bool) {
	filled, index, ok := compactprimary.CompactProjectionTemplateIndex(entry, skeleton, tape)
	if !ok {
		return nil, vibejson.Index{}, false
	}
	for _, e := range index.Entries {
		if e.Flags()&document.TapeFlagEscaped != 0 && uint64(e.End-e.Start) > uint64(cap(keyScratch)) {
			return nil, vibejson.Index{}, false
		}
	}
	return filled, index, true
}

// ResolveProjectionTemplate resolves r against entry using fixed stack arenas
// so projection admission never grows reusable filter buffers.
func (r *UnifiedHoleResolver) ResolveProjectionTemplate(entry compactprimary.TemplateView, keyScratch []byte) int {
	var skeleton [1024]byte
	var tape [128]vibejson.IndexEntry
	filled, index, ok := BuildBoundedTemplateIndex(entry, keyScratch, skeleton[:], tape[:])
	if !ok {
		return UnifiedHoleContainer
	}
	local := *r
	local.keyScratch = keyScratch[:0]
	_, result, matched, ok := local.ResolveWalkLast(filled, index.Entries, 0, 0, 0)
	if !ok || !matched {
		return UnifiedHoleAbsent
	}
	return result
}

// ResolveCompactProjectionFieldsLast resolves every selected path against one
// already-built shape tape. Flat top-level selections share a single pass.
func ResolveCompactProjectionFieldsLast(
	src []byte,
	index vibejson.Index,
	resolvers []UnifiedHoleResolver,
	keyScratch []byte,
	streams []UnifiedProjectionStreamWorkspace,
) bool {
	if len(resolvers) == 0 || len(streams) < len(resolvers) || len(index.Entries) == 0 {
		return false
	}
	for field := range resolvers {
		streams[field].Hole = UnifiedHoleAbsent
		streams[field].View = compactstream.View{}
		streams[field].State = compactprimary.ProjectionSequentialState{Next: -1}
	}
	allTopLevel := true
	for field := range resolvers {
		if _, ok := resolvers[field].TopLevelSegment(); !ok {
			allTopLevel = false
			break
		}
	}
	if allTopLevel {
		return ResolveCompactProjectionTopLevelLast(src, index.Entries, resolvers, keyScratch, streams)
	}
	for field := range resolvers {
		local := resolvers[field]
		local.keyScratch = keyScratch[:0]
		_, result, matched, ok := local.ResolveWalkLast(src, index.Entries, 0, 0, 0)
		if !ok || !matched {
			return false
		}
		streams[field].Hole = result
	}
	return true
}

// ResolveCompactProjectionTopLevelLast resolves flat top-level paths in one
// pass over root object members using SQL-LAST semantics.
func ResolveCompactProjectionTopLevelLast(
	src []byte,
	entries []vibejson.IndexEntry,
	resolvers []UnifiedHoleResolver,
	keyScratch []byte,
	streams []UnifiedProjectionStreamWorkspace,
) bool {
	if len(entries) == 0 || entries[0].Kind() != document.Object {
		return false
	}
	root := &entries[0]
	child := 1
	hole := 0
	for range int(root.Count()) {
		if child < 0 || child+1 >= len(entries) {
			return false
		}
		key := &entries[child]
		value := child + 1
		if key.Flags()&document.TapeFlagKey == 0 {
			return false
		}
		keyBytes, ok := compactprimary.CompactProjectionKeyBytes(src, key, keyScratch)
		if !ok {
			return false
		}
		valueHoles, ok := SubtreeHoles(entries, value)
		if !ok {
			return false
		}
		candidate := hole
		if entries[value].Kind() == document.Array || entries[value].Kind() == document.Object {
			candidate = UnifiedHoleContainer
		}
		for field := range resolvers {
			name, nameOK := resolvers[field].TopLevelSegment()
			if nameOK && bytes.Equal(keyBytes, name) {
				streams[field].Hole = candidate
			}
		}
		hole += valueHoles
		step := int(entries[value].Next)
		if step <= 0 || step > len(entries)-value {
			return false
		}
		child = value + step
	}
	return true
}

func projectCanonicalObjectField(
	stream *compactstream.View,
	rowOrdinal int,
	resolver *UnifiedHoleResolver,
	firstSeg int,
	valueScratch []byte,
	field *UnifiedProjectionField,
) ([]byte, bool) {
	_, peak, bounded := compactprimary.ProjectionValueLen(stream, rowOrdinal)
	if !bounded || peak > 1024 {
		return valueScratch, false
	}
	var segStack [16][]byte
	var segs [][]byte
	segCount := resolver.SegmentCount()
	if segCount <= len(segStack) {
		segs = segStack[:segCount]
	} else {
		segs = make([][]byte, segCount)
	}
	for i := firstSeg; i < segCount; i++ {
		segs[i] = resolver.Segment(i)
	}
	out, val, missing, ok := compactprimary.ProjectCanonicalObjectField(stream, rowOrdinal, segs, firstSeg, valueScratch)
	if !ok {
		return valueScratch, false
	}
	if missing {
		*field = UnifiedProjectionField{Kind: UnifiedProjectionFieldMissing}
		return out, true
	}
	*field = UnifiedProjectionField{
		JSON: val,
		Kind: UnifiedProjectionFieldJSON,
	}
	return out, true
}

// DecodeProjectionField decodes one projected scalar field for (shape, row, rowOrdinal).
func (v *CompactPrimaryStripeView) DecodeProjectionField(
	meta *UnifiedProjectionShapeWorkspace,
	shape, row, rowOrdinal int,
	resolver *UnifiedHoleResolver,
	stream *UnifiedProjectionStreamWorkspace,
	vcc *compactprimary.ProjectionVCCState,
	valueScratch []byte,
	out *UnifiedProjectionField,
) ([]byte, bool) {
	switch {
	case meta.Union:
		return v.unionProjectionFieldAt(shape, rowOrdinal, resolver, stream, valueScratch, out)
	case meta.Raw:
		if stream.Hole == UnifiedHoleContainer || stream.Hole < 0 {
			return valueScratch, false
		}
		return projectCanonicalObjectField(&stream.View, rowOrdinal, resolver, 0, valueScratch, out)
	case stream.Hole == UnifiedHoleAbsent:
		*out = UnifiedProjectionField{Kind: UnifiedProjectionFieldMissing}
		return valueScratch, true
	}
	coord := stream.View.ShapeCoordinate(row, rowOrdinal)
	if stream.View.Kind() == compactstream.KindCrossDelta || stream.View.Kind() == compactstream.KindCrossFD {
		entry, ok := v.ShapeEntry(shape)
		if !ok || !vcc.Ensure(shape, entry, v.rows, v.HasVCC1()) {
			return valueScratch, false
		}
		return compactprimary.ProjectionVCCFieldAt(&stream.View, coord, vcc, valueScratch, out)
	}
	return compactprimary.ProjectionFieldAt(&stream.View, coord, valueScratch, out, &stream.State)
}

func (v *CompactPrimaryStripeView) unionProjectionFieldAt(
	shape, rowOrdinal int,
	resolver *UnifiedHoleResolver,
	stream *UnifiedProjectionStreamWorkspace,
	valueScratch []byte,
	field *UnifiedProjectionField,
) ([]byte, bool) {
	if stream.Hole == UnifiedHoleAbsent {
		*field = UnifiedProjectionField{Kind: UnifiedProjectionFieldMissing}
		return valueScratch, true
	}
	if stream.Hole == UnifiedHoleContainer || stream.Hole < 0 {
		return valueScratch, false
	}
	u, ok := v.UnionShapeEntry(shape)
	if !ok || rowOrdinal < 0 || rowOrdinal >= u.Rows {
		return valueScratch, false
	}
	denseOrd := rowOrdinal
	if stream.Hole > 0 {
		varIdx := stream.Hole - 1
		if varIdx >= u.VarCols {
			return valueScratch, false
		}
		if !u.BitAt(u.RowMask(rowOrdinal), varIdx) {
			*field = UnifiedProjectionField{Kind: UnifiedProjectionFieldMissing}
			return valueScratch, true
		}
		denseOrd = u.DenseOrdinal(rowOrdinal, varIdx)
	}
	start := len(valueScratch)
	if resolver.SegmentCount() == 1 {
		var fieldOK bool
		valueScratch, fieldOK = compactprimary.ProjectionFieldAt(&stream.View, denseOrd, valueScratch, field, &stream.State)
		if !fieldOK {
			return valueScratch[:start], false
		}
		if (field.Kind == UnifiedProjectionFieldJSON || field.Kind == UnifiedProjectionFieldBorrowedJSON) &&
			len(field.JSON) > 0 && (field.JSON[0] == '{' || field.JSON[0] == '[') {
			return valueScratch[:start], false
		}
		return valueScratch, true
	}
	return projectCanonicalObjectField(&stream.View, denseOrd, resolver, 1, valueScratch, field)
}

// VisitResolvedProjection visits selected scalar fields in physical row order.
// Values borrowed into fields are valid only until visit returns.
func (v *CompactPrimaryStripeView) VisitResolvedProjection(
	resolvers []UnifiedHoleResolver,
	shapeSeen []int,
	shapeWork []UnifiedProjectionShapeWorkspace,
	streamWork []UnifiedProjectionStreamWorkspace,
	fields []UnifiedProjectionField,
	valueScratch []byte,
	limit int,
	visit func(row int, fields []UnifiedProjectionField) error,
) (supported, stopped bool, scratch []byte, err error) {
	if v == nil || len(resolvers) == 0 || len(fields) < len(resolvers) ||
		len(shapeSeen) < v.shapeCount || len(shapeWork) < v.shapeCount ||
		len(streamWork) < v.shapeCount*len(resolvers) || visit == nil {
		return false, false, valueScratch, nil
	}
	if limit == 0 || v.rows == 0 {
		return true, limit == 0, valueScratch, nil
	}
	clear(shapeSeen[:v.shapeCount])
	clear(shapeWork[:v.shapeCount])
	clear(streamWork[:v.shapeCount*len(resolvers)])
	vcc := compactprimary.ProjectionVCCState{Shape: -1}
	for row := 0; row < v.rows; row++ {
		if limit > 0 && row >= limit {
			return true, true, valueScratch, nil
		}
		if v.IsOverflow(row) {
			return false, false, valueScratch, nil
		}
		shape := v.RowShape(row)
		if shape < 0 || shape >= v.shapeCount {
			return false, false, valueScratch, nil
		}
		sw := &shapeWork[shape]
		if !sw.Prepared {
			base := shape * len(resolvers)
			sw.Prepared = true
			if !v.PrepareProjectionShape(
				shape, resolvers, sw,
				streamWork[base:base+len(resolvers)], valueScratch,
			) {
				sw.Unsupported = true
				return false, false, valueScratch, nil
			}
		}
		if sw.Unsupported {
			return false, false, valueScratch, nil
		}
		ordinal := v.ShapeOrdinal(row, shape)
		if ordinal < 0 || ordinal >= sw.Rows {
			return false, false, valueScratch, nil
		}
		numFields := len(resolvers)
		base := shape * numFields
		rowStreams := streamWork[base : base+numFields]
		valueScratch = valueScratch[:0]
		for field := range resolvers {
			var ok bool
			valueScratch, ok = v.DecodeProjectionField(
				sw, shape, row, ordinal, &resolvers[field],
				&rowStreams[field], &vcc, valueScratch, &fields[field],
			)
			if !ok {
				return false, false, valueScratch, nil
			}
		}
		if err := visit(row, fields[:len(resolvers)]); err != nil {
			return false, false, valueScratch, err
		}
		shapeSeen[shape]++
	}
	for shape := 0; shape < v.shapeCount; shape++ {
		if shapeSeen[shape] > shapeWork[shape].Rows {
			return false, false, valueScratch, nil
		}
	}
	return true, false, valueScratch, nil
}
