package primaryleaf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/tabledict"
)

type compactSingleHoleStatus uint8

const (
	singleHoleDeclined compactSingleHoleStatus = iota
	singleHoleUnchanged
	singleHoleChanged
)

// PatchStableCanonicalReplacementScalarPatch certifies an exact compact row or
// single int/bool/null hole change against this immutable stripe.
func (v *CompactPrimaryStripeView) PatchStableCanonicalReplacementScalarPatch(
	key []byte,
	slot uint8,
	canonical CanonicalSpanIndex,
	scratch []byte,
) (
	patch CommonPrimaryUnifiedScalarPatch,
	out []byte,
	resolved bool,
	err error,
) {
	out = scratch[:0]
	if v == nil || v.hasUnion || len(key) == 0 || !canonical.Valid() ||
		len(canonical.Bytes()) == 0 {
		return CommonPrimaryUnifiedScalarPatch{}, out, false, nil
	}
	rank, found := v.FindKey(key)
	if !found {
		return CommonPrimaryUnifiedScalarPatch{}, out, false, nil
	}
	return v.PatchStableCanonicalReplacementScalarPatchAtRank(rank, slot, canonical, out)
}

func (v *CompactPrimaryStripeView) matchCompactSingleHole(
	rank, shape, ordinal int,
	entry compactprimary.ShapeView,
	canonical CanonicalSpanIndex,
	scratch []byte,
	scalarOnly bool,
) (
	status compactSingleHoleStatus,
	changedHole int,
	changedValue []byte,
	oldLen int,
	spanStart uint32,
	out []byte,
	err error,
) {
	out = scratch[:0]
	spans := canonical.Spans()
	canonBytes := canonical.Bytes()
	if len(spans) != entry.Template.Holes {
		return singleHoleDeclined, -1, nil, 0, 0, out, nil
	}
	previousCanonical, previousStatic := uint32(0), uint32(0)
	streamRaw := entry.StreamRaw
	changedHole = -1
	hasVCC1Flag := v.HasVCC1()
	var refInt [compactstream.VCCMaxRefHoles]int64
	var refDict [compactstream.VCCMaxRefHoles]uint32
	var refIntMask, refDictMask uint16
	for hole := 0; hole < entry.Template.Holes; hole++ {
		staticEnd := binary.LittleEndian.Uint32(entry.Template.Ends[hole*4:])
		span := spans[hole]
		if staticEnd < previousStatic || span.Start < previousCanonical ||
			span.End < span.Start || int(staticEnd) > len(entry.Template.Static) ||
			int(span.End) > len(canonBytes) ||
			!bytes.Equal(
				entry.Template.Static[previousStatic:staticEnd],
				canonBytes[previousCanonical:span.Start],
			) {
			return singleHoleDeclined, -1, nil, 0, 0, out, nil
		}
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, v.dict)
		if !admitted {
			return singleHoleDeclined, -1, nil, 0, 0, out, fmt.Errorf("%w: compact patch source stream", ErrCommonPrimaryLeafCorrupt)
		}
		coord := ordinal
		if v.shapeCount != 1 || len(v.overflow) != 0 {
			coord = stream.ShapeCoordinate(rank, ordinal)
		}
		if hasVCC1Flag {
			out, admitted = compactstream.AppendStreamHoleVCC1(
				out[:0], stream, hole, coord, true, &refInt, &refDict, &refIntMask, &refDictMask,
			)
		} else if stream.Kind() == compactstream.KindDictionary && stream.DictCount() == 1 && stream.Width() == 0 {
			out = append(out[:0], stream.DictData()...)
		} else {
			out, admitted = stream.AppendValue(out[:0], coord)
		}
		if !admitted {
			return singleHoleDeclined, -1, nil, 0, 0, out, fmt.Errorf("%w: compact patch source value", ErrCommonPrimaryLeafCorrupt)
		}
		newValue := canonBytes[span.Start:span.End]
		if !bytes.Equal(out, newValue) {
			if changedHole >= 0 {
				return singleHoleDeclined, -1, nil, 0, 0, out, nil
			}
			if scalarOnly {
				_, oldScalar := ScalarPatchValueClass(out)
				_, newScalar := ScalarPatchValueClass(newValue)
				if !oldScalar || !newScalar || hole > int(^uint16(0)) ||
					int(span.Start) > int(^uint16(0)) || len(out) == 0 ||
					len(out) >= int(commonPrimaryUnifiedScalarPatchValid) ||
					len(newValue) == 0 || len(newValue) > int(^uint8(0)) {
					return singleHoleDeclined, -1, nil, 0, 0, out, nil
				}
			}
			changedHole = hole
			changedValue = newValue
			oldLen = len(out)
			spanStart = span.Start
		}
		streamRaw = streamRaw[stream.Encoded():]
		previousCanonical = span.End
		previousStatic = staticEnd
	}
	lastStatic := binary.LittleEndian.Uint32(entry.Template.Ends[entry.Template.Holes*4:])
	if lastStatic < previousStatic || int(lastStatic) != len(entry.Template.Static) ||
		int(previousCanonical) > len(canonBytes) ||
		!bytes.Equal(entry.Template.Static[previousStatic:lastStatic], canonBytes[previousCanonical:]) {
		return singleHoleDeclined, -1, nil, 0, 0, out, nil
	}
	if changedHole < 0 {
		return singleHoleUnchanged, -1, nil, 0, 0, out, nil
	}
	return singleHoleChanged, changedHole, changedValue, oldLen, spanStart, out, nil
}

func (v *CompactPrimaryStripeView) verifyReplacementSlot(rank int, slot uint8, errOnBadSlot bool) (bool, error) {
	if v.rows > CommonPrimaryLeafWideSlots {
		return true, nil
	}
	admittedSlot, slotOK := v.PostingSlot(rank)
	if !slotOK {
		if errOnBadSlot {
			return false, fmt.Errorf("%w: compact patch posting slot", ErrCommonPrimaryLeafCorrupt)
		}
		return false, nil
	}
	return admittedSlot == slot, nil
}

func hasDuplicateReplacementKey(replacements []CommonPrimaryUnifiedReplacement, index int) bool {
	key := replacements[index].Key
	for previous := 0; previous < index; previous++ {
		if bytes.Equal(replacements[previous].Key, key) {
			return true
		}
	}
	return false
}

// PatchStableCanonicalReplacementScalarPatchAtRank is the pre-routed sibling of
// PatchStableCanonicalReplacementScalarPatch for callers that already resolved
// rank with FindKey on this exact immutable stripe view.
func (v *CompactPrimaryStripeView) PatchStableCanonicalReplacementScalarPatchAtRank(
	rank int,
	slot uint8,
	canonical CanonicalSpanIndex,
	scratch []byte,
) (
	patch CommonPrimaryUnifiedScalarPatch,
	out []byte,
	resolved bool,
	err error,
) {
	out = scratch[:0]
	if v == nil || v.hasUnion || rank < 0 || rank >= v.rows || !canonical.Valid() ||
		len(canonical.Bytes()) == 0 || v.IsOverflow(rank) {
		return CommonPrimaryUnifiedScalarPatch{}, out, false, nil
	}
	if slotOK, slotErr := v.verifyReplacementSlot(rank, slot, true); slotErr != nil || !slotOK {
		return CommonPrimaryUnifiedScalarPatch{}, out, false, slotErr
	}
	shape, ordinal := 0, rank
	if v.shapeCount != 1 || len(v.overflow) != 0 {
		shape = v.RowShape(rank)
		ordinal = v.ShapeOrdinal(rank, shape)
	}
	entry, entryOK := v.ShapeEntry(shape)
	if !entryOK {
		return CommonPrimaryUnifiedScalarPatch{}, out, false,
			fmt.Errorf("%w: compact patch shape entry", ErrCommonPrimaryLeafCorrupt)
	}
	if ordinal < 0 || ordinal >= entry.Rows {
		return CommonPrimaryUnifiedScalarPatch{}, out, false,
			fmt.Errorf("%w: compact patch shape ordinal", ErrCommonPrimaryLeafCorrupt)
	}
	status, changedHole, changedValue, oldLen, spanStart, out, matchErr := v.matchCompactSingleHole(
		rank, shape, ordinal, entry, canonical, out, true,
	)
	if matchErr != nil {
		return CommonPrimaryUnifiedScalarPatch{}, out, false, matchErr
	}
	if status == singleHoleDeclined {
		return CommonPrimaryUnifiedScalarPatch{}, out, true, nil
	}
	if status == singleHoleUnchanged {
		return NewCommonPrimaryUnifiedScalarPatch(0, 0, 0, 0), out, true, nil
	}
	return NewCommonPrimaryUnifiedScalarPatch(
		uint16(changedHole), uint16(spanStart), uint8(oldLen), uint8(len(changedValue)),
	), out, true, nil
}

func readShapeStreamAt(
	entry compactprimary.ShapeView,
	dict *tabledict.TableDict,
	hole int,
	hasVCC1 bool,
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
) (stream compactstream.View, offset int, ok bool) {
	raw := entry.StreamRaw
	for at := 0; at <= hole; at++ {
		st, admitted := compactstream.AdmittedWithDict(raw, dict)
		if !admitted {
			return compactstream.View{}, 0, false
		}
		if hasVCC1 && at < compactstream.VCCMaxRefHoles {
			refs[at] = st
		}
		if at == hole {
			return st, offset, true
		}
		offset += st.Encoded()
		raw = raw[st.Encoded():]
	}
	return compactstream.View{}, 0, false
}

func appendUniquePatchGroup(groups []compactPrimaryStreamPatch, shape, hole uint16) []compactPrimaryStreamPatch {
	for _, g := range groups {
		if g.shape == shape && g.hole == hole {
			return groups
		}
	}
	return append(groups, compactPrimaryStreamPatch{shape: shape, hole: hole})
}

func (v *CompactPrimaryStripeView) hasUnreplannedVCC1(groups []compactPrimaryStreamPatch) bool {
	for s := range v.shapeCount {
		se, ok := v.ShapeEntry(s)
		if !ok {
			continue
		}
		sr := se.StreamRaw
		for h := range se.Template.Holes {
			st, adm := compactstream.AdmittedWithDict(sr, v.dict)
			if !adm {
				break
			}
			sr = sr[st.Encoded():]
			if st.Kind() != compactstream.KindCrossDelta && st.Kind() != compactstream.KindCrossFD {
				continue
			}
			replanned := false
			for _, g := range groups {
				if int(g.shape) == s && int(g.hole) == h {
					replanned = true
					break
				}
			}
			if !replanned {
				return true
			}
		}
	}
	return false
}

func compactPatchCorrupt(what string) error {
	return fmt.Errorf("%w: compact patch %s", ErrCommonPrimaryLeafCorrupt, what)
}

func (v *CompactPrimaryStripeView) collectReplacementPatches(
	replacements []CommonPrimaryUnifiedReplacement,
	planner *UnifiedLeafPlanner,
	s *CompactStripeBuildScratch,
) (stampChanged bool, ok bool, err error) {
	s.PatchHeap = s.PatchHeap[:0]
	s.patchMods = s.patchMods[:0]
	s.stamp.ranks = s.stamp.ranks[:0]
	for replacementIndex := range replacements {
		replacement := &replacements[replacementIndex]
		if len(replacement.Key) == 0 || len(replacement.Value) == 0 || hasDuplicateReplacementKey(replacements, replacementIndex) {
			return false, false, nil
		}
		rank, found := v.FindKey(replacement.Key)
		if !found || v.IsOverflow(rank) {
			return false, false, nil
		}
		if slotOK, slotErr := v.verifyReplacementSlot(rank, replacement.Slot, true); slotErr != nil || !slotOK {
			return false, false, slotErr
		}
		if replacement.Stamp.IsZero() == v.stamped || !replacement.Stamp.Valid() {
			return false, false, nil
		}
		if v.stamped {
			s.stamp.ranks = append(s.stamp.ranks, int32(rank))
			if RowStamp(v.stamps.At(rank)) != replacement.Stamp {
				stampChanged = true
			}
		}
		if replacement.ScalarPatch.Valid() {
			s.PatchHeap = s.PatchHeap[:0]
			var decoded bool
			s.PatchHeap, decoded = v.AppendValue(s.PatchHeap, rank)
			if !decoded {
				return false, false, compactPatchCorrupt("certified base value")
			}
			if replacement.ScalarPatch.Exact() {
				if !bytes.Equal(s.PatchHeap, replacement.Value) {
					return false, false, nil
				}
				continue
			}
			shape := v.RowShape(rank)
			candidate, entryOK := v.ShapeEntry(shape)
			hole := int(replacement.ScalarPatch.BodyOffset())
			start := int(replacement.ScalarPatch.CanonicalOffset())
			end := start + int(replacement.ScalarPatch.CanonicalLength())
			ordinal := v.ShapeOrdinal(rank, shape)
			if !entryOK || hole < 0 || hole >= candidate.Template.Holes ||
				ordinal < 0 || ordinal > int(^uint16(0)) ||
				shape < 0 || shape > int(^uint16(0)) || start < 0 ||
				end <= start || end > len(replacement.Value) {
				return false, false, nil
			}
			var oldRefs [compactstream.VCCMaxRefHoles]compactstream.View
			hasVCC1Flag := v.HasVCC1()
			oldStream, _, admitted := readShapeStreamAt(candidate, v.dict, hole, hasVCC1Flag, &oldRefs)
			if !admitted {
				return false, false, compactPatchCorrupt("certified source stream")
			}
			baseBytes := len(s.PatchHeap)
			oldLength := replacement.ScalarPatch.OldBodyLength()
			if oldLength <= 0 || start > baseBytes ||
				oldLength > baseBytes-start || len(replacement.Value) !=
				baseBytes-oldLength+int(replacement.ScalarPatch.CanonicalLength()) ||
				!bytes.Equal(s.PatchHeap[:start], replacement.Value[:start]) ||
				!bytes.Equal(s.PatchHeap[start+oldLength:], replacement.Value[end:]) {
				return false, false, nil
			}
			coord := oldStream.ShapeCoordinate(rank, ordinal)
			if hasVCC1Flag {
				s.PatchHeap, decoded = compactprimary.AppendStreamHoleWithOldRefs(s.PatchHeap, oldStream, hole, coord, &oldRefs)
			} else {
				s.PatchHeap, decoded = oldStream.AppendValue(s.PatchHeap, coord)
			}
			oldValue := s.PatchHeap[baseBytes:]
			newValue := replacement.Value[start:end:end]
			_, oldScalar := ScalarPatchValueClass(oldValue)
			_, newScalar := ScalarPatchValueClass(newValue)
			if !decoded || !oldScalar || !newScalar ||
				len(oldValue) != oldLength ||
				!bytes.Equal(oldValue, s.PatchHeap[start:start+oldLength]) ||
				bytes.Equal(oldValue, newValue) {
				return false, false, nil
			}
			s.patchMods = append(s.patchMods, compactPrimaryReplacementPatch{
				shape: uint16(shape), hole: uint16(hole),
				ordinal: uint16(ordinal), value: newValue,
			})
			continue
		}
		canonical, canonicalOK, canonicalErr := planner.CanonicalSpanIndex(replacement.Value)
		if canonicalErr != nil {
			return false, false, canonicalErr
		}
		if !canonicalOK {
			return false, false, nil
		}
		shape := v.RowShape(rank)
		candidate, entryOK := v.ShapeEntry(shape)
		if !entryOK {
			return false, false, compactPatchCorrupt("shape entry")
		}
		ordinal := v.ShapeOrdinal(rank, shape)
		if ordinal < 0 || ordinal >= candidate.Rows {
			return false, false, compactPatchCorrupt("shape ordinal")
		}
		status, changedHole, changedValue, _, _, out, matchErr := v.matchCompactSingleHole(
			rank, shape, ordinal, candidate, canonical, s.PatchHeap, false,
		)
		s.PatchHeap = out
		if matchErr != nil {
			return false, false, matchErr
		}
		if status == singleHoleDeclined {
			return false, false, nil
		}
		if status == singleHoleUnchanged {
			continue
		}
		if shape < 0 || shape > int(^uint16(0)) ||
			changedHole > int(^uint16(0)) ||
			ordinal < 0 || ordinal > int(^uint16(0)) {
			return false, false, compactPatchCorrupt("replacement coordinates")
		}
		s.patchMods = append(s.patchMods, compactPrimaryReplacementPatch{
			shape: uint16(shape), hole: uint16(changedHole),
			ordinal: uint16(ordinal), value: changedValue,
		})
	}
	return stampChanged, true, nil
}

func (v *CompactPrimaryStripeView) expandVCC1PatchGroups(s *CompactStripeBuildScratch) (uint64, error) {
	var checkedShapes, vccExpandedMask uint64
	for _, m := range s.patchMods {
		sh := int(m.shape)
		if sh < 64 && checkedShapes&(1<<uint(sh)) != 0 {
			continue
		}
		if sh < 64 {
			checkedShapes |= 1 << uint(sh)
		}
		entry, entryOK := v.ShapeEntry(sh)
		if !entryOK {
			return 0, compactPatchCorrupt("group shape")
		}
		var depOrRefMask uint16
		sr := entry.StreamRaw
		for h := range entry.Template.Holes {
			st, adm := compactstream.AdmittedWithDict(sr, v.dict)
			if !adm {
				return 0, compactPatchCorrupt("group stream")
			}
			if st.Kind() == compactstream.KindCrossDelta || st.Kind() == compactstream.KindCrossFD {
				if h < compactstream.VCCMaxRefHoles {
					depOrRefMask |= 1 << uint(h)
				}
				if len(st.Data()) < compactprimary.VCCCrossMinHeader(st.Kind()) {
					return 0, compactPatchCorrupt("group vcc1 stream")
				}
				refHole := int(binary.LittleEndian.Uint16(st.Data()[0:]))
				if refHole < h && refHole < compactstream.VCCMaxRefHoles {
					depOrRefMask |= 1 << uint(refHole)
				}
			}
			sr = sr[st.Encoded():]
		}
		needsExpand := false
		for _, mm := range s.patchMods {
			if int(mm.shape) == sh && int(mm.hole) < compactstream.VCCMaxRefHoles && depOrRefMask&(1<<uint(mm.hole)) != 0 {
				needsExpand = true
				break
			}
		}
		if !needsExpand {
			continue
		}
		if sh < 64 {
			vccExpandedMask |= 1 << uint(sh)
		}
		for h := range entry.Template.Holes {
			s.patchGroups = appendUniquePatchGroup(s.patchGroups, m.shape, uint16(h))
		}
	}
	return vccExpandedMask, nil
}

func (v *CompactPrimaryStripeView) replanPatchGroups(
	s *CompactStripeBuildScratch,
	hasVCC1Source bool,
	vccExpandedMask uint64,
) (patchHasStructural, patchHasVCC1 bool, err error) {
	s.PatchStreams = s.PatchStreams[:0]
	rankShape := -1
	shapeRanks := s.ShapeOrder[:0]
	vccShapeCur := -1
	var oldShapeRefs [compactstream.VCCMaxRefHoles]compactstream.View
	for groupIndex := range s.patchGroups {
		group := &s.patchGroups[groupIndex]
		shape := int(group.shape)
		if hasVCC1Source && shape != vccShapeCur {
			s.VCC.Reset()
			vccShapeCur = shape
		}
		entry, entryOK := v.ShapeEntry(shape)
		if !entryOK || int(group.hole) >= entry.Template.Holes {
			return false, false, compactPatchCorrupt("group shape")
		}
		shapeOffset := 0
		if shape != 0 {
			shapeOffset = int(binary.LittleEndian.Uint32(v.shapeDir[(shape-1)*4:]))
		}
		if shapeOffset < 0 || shapeOffset+compactPrimaryShapeHeader > len(v.shapeData) {
			return false, false, compactPatchCorrupt("group shape header")
		}
		templateBytes := int(binary.LittleEndian.Uint32(v.shapeData[shapeOffset+8:]))
		if templateBytes < 0 || compactPrimaryShapeHeader+templateBytes > len(v.shapeData)-shapeOffset {
			return false, false, compactPatchCorrupt("group template bounds")
		}
		oldStream, oldStreamOffset, admitted := readShapeStreamAt(entry, v.dict, int(group.hole), hasVCC1Source, &oldShapeRefs)
		if !admitted {
			return false, false, compactPatchCorrupt("group stream")
		}
		group.offset = v.shapeStart + shapeOffset + compactPrimaryShapeHeader + templateBytes + oldStreamOffset
		group.oldBytes = oldStream.Encoded()
		if group.offset < 0 || group.offset+group.oldBytes > len(v.payload) {
			return false, false, compactPatchCorrupt("group bounds")
		}
		if !oldStream.MatchesShapeRows(entry.Rows, v.rows) {
			return false, false, compactPatchCorrupt("group row coordinates")
		}
		var rankContext compactstream.RankContext
		var ranks []uint16
		rankCandidateEligible := entry.Rows >= compactstream.RestartRows && entry.Rows < v.rows
		if entry.Rows < v.rows && (oldStream.Kind() == compactstream.KindRankAffine || rankCandidateEligible) {
			rankContext = compactstream.NewRankContext(shape, entry.Rows, shapeRanks)
			if rankShape == shape {
				// Reuse already-resolved ranks for this shape.
				ranks = shapeRanks
			} else if oldStream.Kind() == compactstream.KindRankAffine {
				rankContext.Resolve(v)
				ranks = rankContext.Ranks()
				if len(ranks) != entry.Rows {
					return false, false, compactPatchCorrupt("group rank map")
				}
				shapeRanks = ranks
				s.ShapeOrder = shapeRanks
				rankShape = shape
			}
		}
		s.PatchHeap = s.PatchHeap[:0]
		s.PatchEnds = slices.Grow(s.PatchEnds[:0], entry.Rows)[:entry.Rows]
		for row := 0; row < entry.Rows; row++ {
			var decoded bool
			if oldStream.Kind() == compactstream.KindRankAffine && len(ranks) != 0 {
				s.PatchHeap, decoded = oldStream.AppendValue(s.PatchHeap, int(ranks[row]))
			} else if hasVCC1Source {
				s.PatchHeap, decoded = compactprimary.AppendStreamHoleWithOldRefs(s.PatchHeap, oldStream, int(group.hole), row, &oldShapeRefs)
			} else {
				s.PatchHeap, decoded = oldStream.AppendValue(s.PatchHeap, row)
			}
			if !decoded || uint64(len(s.PatchHeap)) > uint64(^uint32(0)) {
				return false, false, compactPatchCorrupt("group value")
			}
			s.PatchEnds[row] = uint32(len(s.PatchHeap))
		}
		s.PatchValues = slices.Grow(s.PatchValues[:0], entry.Rows)[:entry.Rows]
		start := uint32(0)
		for row, end := range s.PatchEnds {
			s.PatchValues[row] = s.PatchHeap[start:end:end]
			start = end
		}
		for _, modification := range s.patchMods {
			if modification.shape != group.shape || modification.hole != group.hole {
				continue
			}
			if int(modification.ordinal) >= entry.Rows {
				return false, false, compactPatchCorrupt("group ordinal")
			}
			s.PatchValues[modification.ordinal] = modification.value
		}
		var rankContextPtr *compactstream.RankContext
		if rankCandidateEligible {
			rankContextPtr = &rankContext
		}
		encoded := s.Stream.EncodeShapeWithRankContext(s.PatchValues, ranks, v.rows, rankContextPtr, v)
		if hasVCC1Source && (shape >= 64 || vccExpandedMask&(1<<uint(shape)) != 0) {
			if vccStream, used := s.VCC.MaybeEncodeShapeVCC1(int(group.hole), encoded); used {
				encoded = vccStream
				patchHasVCC1 = true
			}
		}
		patchHasStructural = patchHasStructural || encoded.Kind() == compactstream.KindStructural
		if rankCandidateEligible && len(rankContext.Ranks()) != 0 {
			shapeRanks = rankContext.Ranks()
			s.ShapeOrder = shapeRanks
			rankShape = shape
		}
		group.newStart = len(s.PatchStreams)
		s.PatchStreams, err = encoded.AppendBinary(s.PatchStreams)
		if err != nil {
			return false, false, err
		}
		group.newEnd = len(s.PatchStreams)
	}
	return patchHasStructural, patchHasVCC1, nil
}

func (v *CompactPrimaryStripeView) prepareSummaryWiden(
	s *CompactStripeBuildScratch,
	replacements []CommonPrimaryUnifiedReplacement,
) (bool, error) {
	if v.summaryCount == 0 {
		return true, nil
	}
	if len(s.SummaryPointers) != v.summaryCount || s.SummaryCodec.Append == nil {
		return false, nil
	}
	st := &s.SummaryState
	st.Resize(v.summaryCount)
	for summary := 0; summary < v.summaryCount; summary++ {
		_, entryBytes, minimum, maximum, valid := compactprimary.SummaryEntryAt(
			v.summaryRaw, summary,
		)
		st.Valid[summary] = valid
		st.Min[summary] = st.Min[summary][:0]
		st.Max[summary] = st.Max[summary][:0]
		if !valid {
			continue
		}
		st.Min[summary] = append(st.Min[summary], minimum...)
		st.Max[summary] = append(st.Max[summary], maximum...)
		pointer := s.SummaryPointers[summary]
		for i := range replacements {
			if err := st.UpdateTerm(summary, pointer, replacements[i].Value, s.SummaryCodec); err != nil {
				return false, err
			}
			if !st.Valid[summary] {
				break
			}
		}
		if st.Valid[summary] &&
			len(st.Min[summary])+len(st.Max[summary]) >
				entryBytes-compactprimary.SummaryHeaderBytes {
			return false, nil
		}
	}
	return true, nil
}

func (v *CompactPrimaryStripeView) assemblePatchedStripe(
	dst []byte,
	generation uint64,
	s *CompactStripeBuildScratch,
	stampSection []byte,
	sourceEnd int,
	valuesChanged, hasVCC1Source, patchHasStructural, patchHasVCC1 bool,
) ([]byte, bool, error) {
	slices.SortFunc(s.patchGroups, func(a, b compactPrimaryStreamPatch) int {
		return a.offset - b.offset
	})
	delta := 0
	for _, group := range s.patchGroups {
		delta += group.newEnd - group.newStart - group.oldBytes
	}
	newPayloadBytes := sourceEnd + delta + len(stampSection)
	need := storeframe.PageHeaderSize + newPayloadBytes + storeframe.PageTrailerSize
	extent := compactprimary.StripeExtentClass(need)
	if newPayloadBytes < compactPrimaryHeaderBytes ||
		extent > CommonPrimaryLeafMaxExtentBytes || extent > len(dst) {
		return nil, false, nil
	}
	logicalID, logicalOK := CommonPrimaryLeafLogicalID(v.header.Bucket)
	if !logicalOK {
		return nil, false, compactPatchCorrupt("logical identity")
	}
	payload, initErr := storeframe.InitPage(dst[:extent], storeframe.PageHeader{
		StoreID: v.header.StoreID, Generation: generation,
		LogicalID: logicalID, PageSize: uint32(extent),
		PayloadLength: uint32(newPayloadBytes), Kind: storeframe.PagePrimaryLeaf,
	})
	if initErr != nil {
		return nil, false, initErr
	}
	cursor, sourceCursor := 0, 0
	for _, group := range s.patchGroups {
		if group.offset < sourceCursor || group.offset+group.oldBytes > sourceEnd {
			return nil, false, compactPatchCorrupt("assembly bounds")
		}
		cursor += copy(payload[cursor:], v.payload[sourceCursor:group.offset])
		cursor += copy(payload[cursor:], s.PatchStreams[group.newStart:group.newEnd])
		sourceCursor = group.offset + group.oldBytes
	}
	cursor += copy(payload[cursor:], v.payload[sourceCursor:sourceEnd])
	cursor += copy(payload[cursor:], stampSection)
	if cursor != newPayloadBytes {
		return nil, false, compactPatchCorrupt("assembly length")
	}
	if len(s.patchGroups) != 0 {
		if patchHasStructural {
			payload[11] |= compactPrimaryHasStructural
		}
		if hasVCC1Source {
			if patchHasVCC1 || v.hasUnreplannedVCC1(s.patchGroups) {
				payload[11] |= compactPrimaryHasVCC1
			} else {
				payload[11] &^= compactPrimaryHasVCC1
			}
		}
		shapeBytes := int64(binary.LittleEndian.Uint32(payload[24:])) + int64(delta)
		if shapeBytes < 0 || shapeBytes > int64(^uint32(0)) {
			return nil, false, compactPatchCorrupt("shape bytes")
		}
		binary.LittleEndian.PutUint32(payload[24:], uint32(shapeBytes))
		s.ShapeDeltas = slices.Grow(s.ShapeDeltas[:0], v.shapeCount)[:v.shapeCount]
		clear(s.ShapeDeltas)
		for _, group := range s.patchGroups {
			s.ShapeDeltas[group.shape] += group.newEnd - group.newStart - group.oldBytes
		}
		cumulative := 0
		for shape := 0; shape < v.shapeCount; shape++ {
			shapeOffset := 0
			if shape != 0 {
				shapeOffset = int(binary.LittleEndian.Uint32(v.shapeDir[(shape-1)*4:]))
			}
			if s.ShapeDeltas[shape] != 0 {
				streamBytesAt := v.shapeStart + shapeOffset + cumulative + 12
				streamBytes := int64(binary.LittleEndian.Uint32(payload[streamBytesAt:])) + int64(s.ShapeDeltas[shape])
				if streamBytes < 0 || streamBytes > int64(^uint32(0)) {
					return nil, false, compactPatchCorrupt("stream bytes")
				}
				binary.LittleEndian.PutUint32(payload[streamBytesAt:], uint32(streamBytes))
			}
			cumulative += s.ShapeDeltas[shape]
			at := compactPrimaryHeaderBytes + shape*4
			end := int64(binary.LittleEndian.Uint32(v.shapeDir[shape*4:])) + int64(cumulative)
			if end <= 0 || end > int64(^uint32(0)) {
				return nil, false, compactPatchCorrupt("shape directory")
			}
			binary.LittleEndian.PutUint32(payload[at:], uint32(end))
		}
	}
	if valuesChanged && v.summaryCount != 0 {
		summaryStart := len(payload) - len(stampSection) - len(v.summaryRaw)
		if summaryStart < 0 || !compactprimary.RewriteSummaries(payload[summaryStart:summaryStart+len(v.summaryRaw)], v.summaryCount, &s.SummaryState) {
			return nil, false, compactPatchCorrupt("summary rewrite")
		}
	}
	page := dst[:extent]
	if _, err := storeframe.SealInitializedPage(page); err != nil {
		return nil, false, err
	}
	return page, true, nil
}

// PatchCompactPrimaryStripeReplacements is the exact existing-row COW fast
// path for compact stripes. Every replacement must retain its admitted JSON
// shape and change at most one scalar hole.
func (v *CompactPrimaryStripeView) PatchCompactPrimaryStripeReplacements(
	dst []byte,
	generation uint64,
	replacements []CommonPrimaryUnifiedReplacement,
	planner *UnifiedLeafPlanner,
	s *CompactStripeBuildScratch,
) (page []byte, ok bool, err error) {
	if v == nil || planner == nil || s == nil || v.hasUnion || len(v.page) == 0 ||
		len(dst) < len(v.page) || len(replacements) == 0 ||
		generation <= v.header.Generation || generation >= uint64(1)<<48 ||
		BytesOverlap(dst[:len(v.page)], v.page) {
		return nil, false, nil
	}
	stampChanged, ok, err := v.collectReplacementPatches(replacements, planner, s)
	if err != nil || !ok {
		return nil, false, err
	}
	valuesChanged := len(s.patchMods) != 0
	if !valuesChanged && !stampChanged {
		page, err := CloneCompactPrimaryStripeGeneration(dst, v.page, generation)
		return page, err == nil, err
	}
	if valuesChanged {
		if summariesFit, summaryErr := v.prepareSummaryWiden(s, replacements); summaryErr != nil || !summariesFit {
			return nil, false, summaryErr
		}
	}
	stampSection := s.stamp.section[:0]
	if stampChanged {
		s.stamp.stamps = slices.Grow(s.stamp.stamps[:0], v.rows)[:v.rows]
		for row := range s.stamp.stamps {
			s.stamp.stamps[row] = v.stamps.At(row)
		}
		for i, rank := range s.stamp.ranks {
			s.stamp.stamps[rank] = compactprimary.RowStamp(replacements[i].Stamp)
		}
		var stampErr error
		stampSection, s.stamp.entries, stampErr = compactprimary.AppendStampSection(
			stampSection, s.stamp.stamps, s.stamp.entries,
		)
		if stampErr != nil {
			return nil, false, stampErr
		}
		s.stamp.section = stampSection
	} else if v.stamped {
		stampSection = v.payload[len(v.payload)-v.stampBytes:]
	}
	sourceEnd := len(v.payload) - v.stampBytes

	s.patchGroups = s.patchGroups[:0]
	for _, modification := range s.patchMods {
		s.patchGroups = appendUniquePatchGroup(s.patchGroups, modification.shape, modification.hole)
	}
	hasVCC1Source := v.HasVCC1()
	var vccExpandedMask uint64
	if hasVCC1Source {
		vccExpandedMask, err = v.expandVCC1PatchGroups(s)
		if err != nil {
			return nil, false, err
		}
	}
	slices.SortFunc(s.patchGroups, func(a, b compactPrimaryStreamPatch) int {
		if a.shape != b.shape {
			return int(a.shape) - int(b.shape)
		}
		return int(a.hole) - int(b.hole)
	})
	patchHasStructural, patchHasVCC1, err := v.replanPatchGroups(s, hasVCC1Source, vccExpandedMask)
	if err != nil {
		return nil, false, err
	}
	return v.assemblePatchedStripe(
		dst, generation, s, stampSection, sourceEnd,
		valuesChanged, hasVCC1Source, patchHasStructural, patchHasVCC1,
	)
}
