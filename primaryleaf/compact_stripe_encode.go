package primaryleaf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/structural"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/tabledict"
	"github.com/thesyncim/vibejson"
)

type compactPrimaryReplacementPatch struct {
	shape   uint16
	hole    uint16
	ordinal uint16
	value   []byte
}

type compactPrimaryStreamPatch struct {
	shape    uint16
	hole     uint16
	offset   int
	oldBytes int
	newStart int
	newEnd   int
}

type compactStripeStampScratch struct {
	ranks   []int32
	stamps  []compactprimary.RowStamp
	entries []compactprimary.RowStamp
	section []byte
}

// CompactStripeBuildScratch holds reusable buffers for building and patching
// VCS1 compact primary stripes without steady-state allocations.
type CompactStripeBuildScratch struct {
	Payload      []byte
	ShapeOrder   []uint16
	ShapeEnds    []uint16
	ShapeCodes   []byte
	StreamValues [][]byte
	Counts       []uint16
	Overflow     []byte
	Stream       compactstream.Scratch
	PatchHeap    []byte
	PatchEnds    []uint32
	PatchValues  [][]byte
	patchMods    []compactPrimaryReplacementPatch
	patchGroups  []compactPrimaryStreamPatch
	PatchStreams []byte
	ShapeDeltas  []int
	stamp        compactStripeStampScratch
	ShapeRemap   []int32
	ShapeRaw     []bool
	RawDocs      []byte
	RawEnds      []uint32
	VCC          compactstream.VCCShapeScratch
	EnableVCC1   bool

	BulkFSSTEnabled bool
	BulkFSSTHints   [][]byte
	BulkShapeHints  [4]compactprimary.BulkShapeFSSTCache
	FSSTHintView    *CompactPrimaryStripeView

	// Optional hooks supplied by higher-level callers (e.g. storeio's
	// column-preserving merge, union-shape encoder, and summary term codec).
	KeepKeysFunc    func(keys [][]byte) (compactstream.Encoding, bool)
	MergeColumnFunc func(hole int, ranks []uint16) (compactstream.Encoding, error)
	HasMergeFrom    bool
	TryBuildUnion   func(rowCount, shapeCount, outShapeCount int, hasOverflow bool, standardPayload []byte, dict *tabledict.TableDict) (unionPayload []byte, used bool, err error)
	SummaryPointers []vibejson.CompiledPointer
	SummaryState    compactprimary.SummaryState
	SummaryCodec    compactprimary.SummaryTermCodec
}

// SetBulkFSSTHints toggles cross-leaf FSST symbol-table reuse during bulk
// sorted ingest. Disabling clears all cached headers.
func (s *CompactStripeBuildScratch) SetBulkFSSTHints(enabled bool) {
	if s == nil {
		return
	}
	s.BulkFSSTEnabled = enabled
	if !enabled {
		for i := range s.BulkFSSTHints {
			s.BulkFSSTHints[i] = s.BulkFSSTHints[i][:0]
		}
		for si := range s.BulkShapeHints {
			s.BulkShapeHints[si].Clear()
		}
	}
}

// SetBaseFSSTHint supplies an admitted base stripe whose StructuralFSST symbol
// tables may be reused when re-encoding matching shapes. Callers must clear
// it with SetBaseFSSTHint(nil) immediately after encoding.
func (s *CompactStripeBuildScratch) SetBaseFSSTHint(base *CompactPrimaryStripeView) {
	if s == nil {
		return
	}
	s.FSSTHintView = base
	s.Stream.SetFSSTHintBody(nil)
	s.Stream.SetSkipFSST(false)
}

// PlanSingletonRawRemap merges multiple eligible single-row shapes into one
// shared raw shape when doing so reduces fixed per-shape framing overhead.
func (s *CompactStripeBuildScratch) PlanSingletonRawRemap(
	planner *UnifiedLeafPlanner,
	counts []uint16,
	shapeCount, restarts int,
) (outShapeCount int, remapped bool) {
	s.ShapeRemap = s.ShapeRemap[:0]
	s.ShapeRaw = s.ShapeRaw[:0]
	if planner.OpaqueValues || planner.vrt1Shape != 0 || shapeCount <= 1 {
		return shapeCount, false
	}
	existingRaw, eligible, saved := -1, 0, 0
	for shape := range shapeCount {
		if counts[shape] == 0 {
			continue
		}
		plan := &planner.Shapes[shape]
		if plan.Holes == 1 && plan.StaticBytes == 0 {
			existingRaw = shape
			continue
		}
		if counts[shape] != 1 {
			continue
		}
		if dedicated := 4 + compactPrimaryShapeHeader + (8 + (plan.Holes+1)*4) + 2*restarts + compactstream.HeaderBytes*plan.Holes; dedicated > 2 {
			eligible++
			saved += dedicated - 2
		}
	}
	sharedFixed := 4 + compactPrimaryShapeHeader + 16 + 2*restarts + compactstream.HeaderBytes
	if existingRaw >= 0 {
		sharedFixed = 0
	}
	if (eligible < 2 && !(existingRaw >= 0 && eligible > 0)) || saved <= sharedFixed {
		return shapeCount, false
	}
	s.ShapeRemap = slices.Grow(s.ShapeRemap[:0], shapeCount)[:shapeCount]
	s.ShapeRaw = slices.Grow(s.ShapeRaw[:0], shapeCount)[:shapeCount]
	clear(s.ShapeRaw)
	sharedRawOut, out := -1, 0
	for shape := range shapeCount {
		if counts[shape] == 0 {
			s.ShapeRemap[shape] = -1
			continue
		}
		plan := &planner.Shapes[shape]
		isRaw := plan.Holes == 1 && plan.StaticBytes == 0
		if !isRaw && counts[shape] == 1 {
			dedicated := 4 + compactPrimaryShapeHeader + (8 + (plan.Holes+1)*4) + 2*restarts + compactstream.HeaderBytes*plan.Holes
			isRaw = dedicated > 2
		}
		if isRaw {
			if sharedRawOut < 0 {
				sharedRawOut = out
				s.ShapeRaw[out] = true
				out++
			}
			s.ShapeRemap[shape] = int32(sharedRawOut)
			continue
		}
		s.ShapeRemap[shape] = int32(out)
		out++
	}
	return out, true
}

func (s *CompactStripeBuildScratch) encodeRawRemappedShape(
	payload []byte,
	planner *UnifiedLeafPlanner,
	shapeRows []uint16,
	rowCount, entryStart, outShape, shapeDataStart int,
	hasStructural, hasTableDict *bool,
) ([]byte, error) {
	binary.LittleEndian.PutUint32(payload[entryStart:], uint32(len(shapeRows)))
	binary.LittleEndian.PutUint16(payload[entryStart+4:], 1)
	templateStart := len(payload)
	payload = compactprimary.AppendZeroBytes(payload, 8+2*4)
	binary.LittleEndian.PutUint16(payload[templateStart:], 1)
	binary.LittleEndian.PutUint32(payload[entryStart+8:], 16)
	streamsStart := len(payload)
	s.RawDocs = s.RawDocs[:0]
	s.RawEnds = slices.Grow(s.RawEnds[:0], len(shapeRows))[:0]
	for _, encodedRow := range shapeRows {
		rowIndex := int(encodedRow)
		row := &planner.Rows[rowIndex]
		origPlan := &planner.Shapes[row.Shape]
		if origPlan.Template != nil {
			s.RawDocs = appendCanonicalFromUnifiedSpans(
				s.RawDocs, origPlan.Template, planner.Heap, planner.Spans[row.SpanStart:row.SpanEnd],
			)
		} else if origPlan.Holes == 1 && origPlan.StaticBytes == 0 {
			span := planner.Spans[row.SpanStart]
			s.RawDocs = append(s.RawDocs, planner.CanonicalOf(rowIndex)[span.Start:span.End]...)
		} else {
			s.RawDocs = append(s.RawDocs, planner.CanonicalOf(rowIndex)...)
		}
		s.RawEnds = append(s.RawEnds, uint32(len(s.RawDocs)))
	}
	s.StreamValues = slices.Grow(s.StreamValues[:0], len(shapeRows))[:len(shapeRows)]
	prev := uint32(0)
	for ordinal, end := range s.RawEnds {
		s.StreamValues[ordinal] = s.RawDocs[prev:end]
		prev = end
	}
	stream := s.Stream.EncodeShapeInto(s.StreamValues, shapeRows, rowCount)
	*hasStructural = *hasStructural || stream.Kind() == compactstream.KindStructural
	*hasTableDict = *hasTableDict || stream.Kind() == compactstream.KindDictFSST
	var err error
	payload, err = stream.AppendBinary(payload)
	if err != nil {
		return nil, err
	}
	binary.LittleEndian.PutUint32(payload[entryStart+12:], uint32(len(payload)-streamsStart))
	binary.LittleEndian.PutUint32(payload[compactPrimaryHeaderBytes+outShape*4:], uint32(len(payload)-shapeDataStart))
	return payload, nil
}

func (s *CompactStripeBuildScratch) findShapeFSSTHints(
	templateRaw []byte, outShape, holes int,
) (hintStreamRaw []byte, hintRows int, hintActive bool, bulkSlot *compactprimary.BulkShapeFSSTCache) {
	if hv := s.FSSTHintView; hv != nil {
		if he, ok := hv.ShapeEntry(outShape); ok && he.Template.Holes == holes && bytes.Equal(he.Template.Raw, templateRaw) {
			return he.StreamRaw, he.Rows, true, nil
		}
		for hi := range hv.ShapeCount() {
			if hi == outShape {
				continue
			}
			if he, ok := hv.ShapeEntry(hi); ok && he.Template.Holes == holes && bytes.Equal(he.Template.Raw, templateRaw) {
				return he.StreamRaw, he.Rows, true, nil
			}
		}
	}
	if s.BulkFSSTEnabled {
		for si := range s.BulkShapeHints {
			c := &s.BulkShapeHints[si]
			if len(c.Template) == 0 {
				c.Clear()
				c.Template = append(c.Template[:0], templateRaw...)
				return nil, 0, false, c
			}
			if bytes.Equal(c.Template, templateRaw) {
				return nil, 0, false, c
			}
		}
	}
	return nil, 0, false, nil
}

func fillShapeHoleValues(values [][]byte, planner *UnifiedLeafPlanner, shapeRows []uint16, hole int) {
	for ordinal, encodedRow := range shapeRows {
		rowIndex := int(encodedRow)
		span := planner.Spans[int(planner.Rows[rowIndex].SpanStart)+hole]
		values[ordinal] = planner.CanonicalOf(rowIndex)[span.Start:span.End]
	}
}

func (s *CompactStripeBuildScratch) encodeStandardShape(
	payload []byte,
	planner *UnifiedLeafPlanner,
	plan *UnifiedLeafShape,
	dict *tabledict.TableDict,
	shapeRows []uint16,
	rowCount, entryStart, outShape, shapeDataStart int,
	hasStructural, hasTableDict, hasVCC1 *bool,
) ([]byte, error) {
	binary.LittleEndian.PutUint32(payload[entryStart:], uint32(len(shapeRows)))
	binary.LittleEndian.PutUint16(payload[entryStart+4:], uint16(plan.Holes))

	templateStart := len(payload)
	payload = AppendCompactPrimaryTemplate(payload, planner, plan)
	templateBytes := len(payload) - templateStart
	if templateBytes != plan.EntryBytes {
		return nil, fmt.Errorf("%w: compact stripe template drift", ErrInvalidWrite)
	}
	payload = compactprimary.MaybeDictTemplate(payload, entryStart, templateStart, compactShapeDictTpl, dict, hasTableDict)
	templateBytes = len(payload) - templateStart
	binary.LittleEndian.PutUint32(payload[entryStart+8:], uint32(templateBytes))

	streamsStart := len(payload)
	for _, encodedRow := range shapeRows {
		row := &planner.Rows[int(encodedRow)]
		if int(row.SpanEnd-row.SpanStart) != plan.Holes {
			return nil, fmt.Errorf("%w: compact stripe hole count", ErrInvalidWrite)
		}
	}
	s.StreamValues = slices.Grow(s.StreamValues[:0], len(shapeRows))[:len(shapeRows)]
	s.VCC.Reset()
	var hintStreamRaw []byte
	var hintRows int
	var hintActive bool
	var bulkSlot *compactprimary.BulkShapeFSSTCache
	if payload[entryStart+6] == 0 {
		hintStreamRaw, hintRows, hintActive, bulkSlot = s.findShapeFSSTHints(payload[templateStart:streamsStart], outShape, plan.Holes)
	}
	var err error
	for hole := range plan.Holes {
		s.Stream.SetFSSTHintBody(nil)
		s.Stream.SetSkipFSST(false)
		if s.HasMergeFrom && s.MergeColumnFunc != nil {
			stream, mErr := s.MergeColumnFunc(hole, shapeRows)
			if mErr != nil {
				return nil, mErr
			}
			*hasStructural = *hasStructural || stream.Kind() == compactstream.KindStructural
			*hasTableDict = *hasTableDict || stream.Kind() == compactstream.KindDictFSST
			if payload, err = stream.AppendBinary(payload); err != nil {
				return nil, err
			}
			continue
		}
		if hintActive {
			var hintDict *tabledict.TableDict
			if s.FSSTHintView != nil {
				hintDict = s.FSSTHintView.dict
			}
			if hs, adm := compactstream.AdmittedWithDict(hintStreamRaw, hintDict); adm {
				if hs.Kind() == compactstream.KindStructural && len(hs.Data()) >= structural.HeaderLen && structural.StructuralKind(hs.Data()[3]) == structural.StructuralFSST {
					s.Stream.SetFSSTHintBody(hs.Data())
				} else if hs.Kind() != compactstream.KindStructural && hintRows >= 16 && len(shapeRows) < hintRows*2 {
					s.Stream.SetSkipFSST(true)
				}
				hintStreamRaw = hintStreamRaw[hs.Encoded():]
			} else {
				hintActive = false
			}
		} else if bulkSlot != nil && hole < 64 {
			if hole < len(bulkSlot.Hints) && len(bulkSlot.Hints[hole]) > 0 {
				s.Stream.SetFSSTHintBody(bulkSlot.Hints[hole])
			} else if bulkSlot.SkipMask&(uint64(1)<<uint(hole)) != 0 {
				s.Stream.SetSkipFSST(true)
			}
		} else if s.BulkFSSTEnabled && outShape == 0 && hole < len(s.BulkFSSTHints) && len(s.BulkFSSTHints[hole]) > 0 {
			s.Stream.SetFSSTHintBody(s.BulkFSSTHints[hole])
		}
		fillShapeHoleValues(s.StreamValues, planner, shapeRows, hole)
		stream := s.Stream.EncodeShapeInto(s.StreamValues, shapeRows, rowCount)
		s.Stream.SetFSSTHintBody(nil)
		s.Stream.SetSkipFSST(false)
		if bulkSlot != nil && hole < 64 {
			if stream.Kind() == compactstream.KindStructural && len(stream.Data()) >= structural.HeaderLen && structural.StructuralKind(stream.Data()[3]) == structural.StructuralFSST {
				if hdr, ok := structuralfsst.SerializedHeader(stream.Data()); ok {
					compactprimary.SetFSSTHint(&bulkSlot.Hints, hole, hdr)
					bulkSlot.SkipMask &^= uint64(1) << uint(hole)
				}
			} else if stream.Kind() != compactstream.KindStructural && len(shapeRows) >= 32 {
				bulkSlot.SkipMask |= uint64(1) << uint(hole)
			}
		} else if s.BulkFSSTEnabled && outShape == 0 && hole < 64 && stream.Kind() == compactstream.KindStructural {
			if hdr, ok := structuralfsst.SerializedHeader(stream.Data()); ok {
				compactprimary.SetFSSTHint(&s.BulkFSSTHints, hole, hdr)
			}
		}
		if s.EnableVCC1 && len(shapeRows) >= compactstream.VCCMinShapeRows {
			if vccStream, used := s.VCC.MaybeEncodeShapeVCC1(hole, stream); used {
				stream = vccStream
				*hasVCC1 = true
			}
		}
		*hasStructural = *hasStructural || stream.Kind() == compactstream.KindStructural
		*hasTableDict = *hasTableDict || stream.Kind() == compactstream.KindDictFSST
		if payload, err = stream.AppendBinary(payload); err != nil {
			return nil, err
		}
	}
	binary.LittleEndian.PutUint32(payload[entryStart+12:], uint32(len(payload)-streamsStart))
	binary.LittleEndian.PutUint32(payload[compactPrimaryHeaderBytes+outShape*4:], uint32(len(payload)-shapeDataStart))
	return payload, nil
}

func appendCanonicalFromUnifiedSpans(dst, template, heap []byte, spans []UnifiedTokenSpan) []byte {
	holes := int(binary.LittleEndian.Uint16(template))
	ends := template[8 : 8+(holes+1)*4]
	static := template[8+(holes+1)*4:]
	prev := uint32(0)
	for i := range holes {
		end := binary.LittleEndian.Uint32(ends[i*4:])
		dst = append(dst, static[prev:end]...)
		dst = append(dst, heap[spans[i].Start:spans[i].End]...)
		prev = end
	}
	end := binary.LittleEndian.Uint32(ends[holes*4:])
	return append(dst, static[prev:end]...)
}

// AppendCompactPrimaryTemplate appends shape's raw template entry (either
// adopted verbatim or serialized from planner's canonical row and spans).
func AppendCompactPrimaryTemplate(
	dst []byte,
	planner *UnifiedLeafPlanner,
	shape *UnifiedLeafShape,
) []byte {
	if shape.Template != nil {
		return append(dst, shape.Template...)
	}
	start := len(dst)
	hdrLen := 8 + (shape.Holes+1)*4
	dst = slices.Grow(dst, hdrLen)[:start+hdrLen]
	clear(dst[start : start+hdrLen])
	binary.LittleEndian.PutUint16(dst[start:], uint16(shape.Holes))
	binary.LittleEndian.PutUint32(dst[start+4:], uint32(shape.StaticBytes))
	row := shape.FirstRow
	canonical := planner.CanonicalOf(row)
	spans := planner.Spans[planner.Rows[row].SpanStart:planner.Rows[row].SpanEnd]
	previous, written := uint32(0), 0
	for segment := 0; segment <= len(spans); segment++ {
		end := uint32(len(canonical))
		if segment < len(spans) {
			end = spans[segment].Start
		}
		dst = append(dst, canonical[previous:end]...)
		written += int(end - previous)
		binary.LittleEndian.PutUint32(dst[start+8+segment*4:], uint32(written))
		if segment < len(spans) {
			previous = spans[segment].End
		}
	}
	return dst
}

// BuildPreparedCompactPrimaryStripePayloadRows builds a VCS1 stripe payload
// from rowCount rows already extracted into planner.
func BuildPreparedCompactPrimaryStripePayloadRows(
	rowCount int,
	planner *UnifiedLeafPlanner,
	s *CompactStripeBuildScratch,
	dict *tabledict.TableDict,
) ([]byte, error) {
	if planner == nil || s == nil || rowCount < 0 || rowCount > len(planner.Rows) || rowCount > CompactPrimaryStripeMaxRows {
		return nil, fmt.Errorf("%w: prepared compact stripe input", ErrInvalidWrite)
	}
	shapeCount, overflowCount := 0, 0
	for row := range rowCount {
		if shape := int(planner.Rows[row].Shape); shape >= 0 {
			shapeCount = max(shapeCount, shape+1)
		}
		if _, overflow := planner.OverflowAt(row); overflow {
			overflowCount++
		}
	}
	if shapeCount > rowCount || shapeCount > len(planner.Shapes) || shapeCount > int(^uint16(0)) {
		return nil, fmt.Errorf("%w: compact stripe shapes", ErrInvalidWrite)
	}
	hasOverflow := overflowCount != 0
	s.Counts = slices.Grow(s.Counts[:0], shapeCount)[:shapeCount]
	clear(s.Counts)
	for row := range rowCount {
		shape := int(planner.Rows[row].Shape)
		if shape < 0 {
			if _, overflow := planner.OverflowAt(row); !overflow {
				return nil, fmt.Errorf("%w: compact stripe row shape", ErrInvalidWrite)
			}
			continue
		}
		if shape >= shapeCount {
			return nil, fmt.Errorf("%w: compact stripe row shape", ErrInvalidWrite)
		}
		s.Counts[shape]++
	}
	restarts := (rowCount + compactstream.RestartRows - 1) / compactstream.RestartRows
	outShapeCount, remapped := s.PlanSingletonRawRemap(planner, s.Counts, shapeCount, restarts)
	shapeWidth := compactprimary.CompactShapeWidth(outShapeCount, hasOverflow)
	shapeCodeBytes := (rowCount*shapeWidth + 7) / 8
	rankBytes64 := uint64(restarts) * uint64(outShapeCount) * 2
	if rankBytes64 > uint64(^uint32(0)) {
		return nil, fmt.Errorf("%w: compact stripe rank checkpoints", ErrInvalidWrite)
	}
	rankBytes := int(rankBytes64)

	var shapeEnds, shapeOrder []uint16
	var shapeCodes []byte
	s.Counts, shapeEnds, shapeOrder, shapeCodes = compactprimary.PackShapeCodesAndOrder(
		s.Counts, s.ShapeEnds, s.ShapeOrder, s.ShapeCodes,
		rowCount, outShapeCount, shapeWidth,
		func(row int) int {
			if shape := int(planner.Rows[row].Shape); shape >= 0 && remapped {
				return int(s.ShapeRemap[shape])
			} else {
				return shape
			}
		},
	)
	s.ShapeEnds, s.ShapeOrder, s.ShapeCodes = shapeEnds, shapeOrder, shapeCodes

	s.StreamValues = slices.Grow(s.StreamValues[:0], rowCount)[:rowCount]
	keys := s.StreamValues
	for row := range rowCount {
		keys[row] = planner.KeyAt(row)
	}

	headerBytes := compactPrimaryHeaderBytes + 4*outShapeCount
	s.Payload = slices.Grow(s.Payload[:0], headerBytes)[:headerBytes]
	clear(s.Payload)
	payload := s.Payload
	copy(payload, compactPrimaryMagic)
	binary.LittleEndian.PutUint32(payload[4:], uint32(rowCount))
	binary.LittleEndian.PutUint16(payload[8:], uint16(outShapeCount))
	payload[10] = byte(shapeWidth)
	if hasOverflow {
		payload[11] = compactPrimaryHasOverflow
	}
	keyStart := len(payload)
	var keyEncoding compactstream.Encoding
	var kept bool
	if s.KeepKeysFunc != nil {
		keyEncoding, kept = s.KeepKeysFunc(keys)
	}
	if !kept {
		keyEncoding = s.Stream.EncodeKeysInto(keys)
	}
	var err error
	if payload, err = keyEncoding.AppendBinary(payload); err != nil {
		return nil, err
	}
	binary.LittleEndian.PutUint32(payload[12:], uint32(len(payload)-keyStart))

	slotStart := len(payload)
	if rowCount <= CommonPrimaryLeafWideSlots {
		writeSlots := false
		for row := range rowCount {
			if planner.SlotAt(row) != 0 {
				for r := range rowCount {
					if planner.SlotAt(r) != uint8(r) {
						writeSlots = true
						break
					}
				}
				break
			}
		}
		if writeSlots {
			var used [4]uint64
			for row := range rowCount {
				slot := planner.SlotAt(row)
				bit := uint64(1) << uint(slot&63)
				if used[slot>>6]&bit != 0 {
					return nil, fmt.Errorf("%w: compact stripe duplicate slot", ErrInvalidWrite)
				}
				used[slot>>6] |= bit
				payload = append(payload, slot)
			}
		}
	}
	binary.LittleEndian.PutUint32(payload[16:], uint32(shapeCodeBytes))
	binary.LittleEndian.PutUint32(payload[20:], uint32(rankBytes))
	binary.LittleEndian.PutUint32(payload[28:], uint32(len(payload)-slotStart))
	if hasOverflow {
		bitmapBytes := (rowCount + 7) / 8
		s.Overflow = slices.Grow(s.Overflow[:0], bitmapBytes)[:bitmapBytes]
		clear(s.Overflow)
		for row := range rowCount {
			if _, overflow := planner.OverflowAt(row); overflow {
				s.Overflow[row>>3] |= byte(1) << uint(row&7)
			}
		}
		payload = append(payload, s.Overflow...)
		for row := range rowCount {
			if ref, overflow := planner.OverflowAt(row); overflow {
				start := len(payload)
				payload = compactprimary.AppendZeroBytes(payload, storeframe.PageRefSize)
				storeframe.EncodePageRef(payload[start:], ref)
			}
		}
	}
	payload = append(payload, shapeCodes...)
	payload = compactprimary.AppendShapeRankTable(payload, s.Counts, shapeCodes, rowCount, outShapeCount, shapeWidth, restarts)

	shapeDataStart := len(payload)
	hasStructural, hasTableDict, hasVCC1 := false, false, false
	s.Stream.SetTableDict(dict)
	defer s.Stream.SetTableDict(nil)
	for outShape := range outShapeCount {
		shapeStart := uint16(0)
		if outShape != 0 {
			shapeStart = shapeEnds[outShape-1]
		}
		shapeRows := shapeOrder[shapeStart:shapeEnds[outShape]]
		entryStart := len(payload)
		payload = compactprimary.AppendZeroBytes(payload, compactPrimaryShapeHeader)
		if remapped && s.ShapeRaw[outShape] {
			payload, err = s.encodeRawRemappedShape(
				payload, planner, shapeRows, rowCount, entryStart, outShape, shapeDataStart,
				&hasStructural, &hasTableDict,
			)
		} else {
			origShape := outShape
			if remapped {
				origShape = int(planner.Rows[shapeRows[0]].Shape)
			}
			payload, err = s.encodeStandardShape(
				payload, planner, &planner.Shapes[origShape], dict,
				shapeRows, rowCount, entryStart, outShape, shapeDataStart,
				&hasStructural, &hasTableDict, &hasVCC1,
			)
		}
		if err != nil {
			return nil, err
		}
	}
	shapeBytes := len(payload) - shapeDataStart
	binary.LittleEndian.PutUint32(payload[24:], uint32(shapeBytes))
	summaryStart := len(payload)
	payload = compactprimary.AppendPreparedSummaries(payload, &s.SummaryState, len(s.SummaryPointers), rowCount)
	binary.LittleEndian.PutUint16(payload[32:], uint16(len(s.SummaryPointers)))
	binary.LittleEndian.PutUint32(payload[36:], uint32(len(payload)-summaryStart))

	stamped := false
	if planner.GraphRecords == nil && rowCount > 0 {
		anyStamp := false
		for row := range rowCount {
			if st := planner.Records[row].Stamp(); !st.IsZero() {
				anyStamp = true
				break
			}
		}
		if anyStamp {
			s.stamp.stamps = slices.Grow(s.stamp.stamps[:0], rowCount)[:rowCount]
			for row := range rowCount {
				st := planner.Records[row].Stamp()
				if st.IsZero() || !st.Valid() {
					return nil, fmt.Errorf("%w: compact stripe row stamp", ErrInvalidWrite)
				}
				s.stamp.stamps[row] = compactprimary.RowStamp(st)
			}
			payload, s.stamp.entries, err = compactprimary.AppendStampSection(payload, s.stamp.stamps, s.stamp.entries)
			if err != nil {
				return nil, err
			}
			stamped = true
		}
	}
	if stamped {
		payload[11] |= compactPrimaryHasStamps
	}
	if hasStructural {
		payload[11] |= compactPrimaryHasStructural
	}
	if hasTableDict {
		payload[11] |= compactPrimaryHasTableDict
	}
	if hasVCC1 {
		payload[11] |= compactPrimaryHasVCC1
	}
	s.Payload = payload
	if !planner.OpaqueValues && planner.vrt1Shape == 0 && shapeCount > 1 && !hasVCC1 && s.TryBuildUnion != nil {
		if unionPayload, used, uErr := s.TryBuildUnion(rowCount, shapeCount, outShapeCount, hasOverflow, payload, dict); uErr != nil {
			return nil, uErr
		} else if used {
			return unionPayload, nil
		}
	}
	return payload, nil
}

// PrepareCompactPrimaryStripe validates and extracts records into planner.
func PrepareCompactPrimaryStripe(
	records []CommonPrimaryLeafRecord,
	planner *UnifiedLeafPlanner,
	unplaced bool,
) error {
	if planner == nil || len(records) > CompactPrimaryStripeMaxRows {
		return fmt.Errorf("%w: compact stripe input", ErrInvalidWrite)
	}
	for row := range records {
		if len(records[row].Key) == 0 || len(records[row].Key) > CommonPrimaryLeafMaxKeyBytes ||
			(records[row].Value.IsOverflow() == (len(records[row].Value.Inline) != 0)) ||
			row != 0 && bytes.Compare(records[row-1].Key, records[row].Key) >= 0 {
			return fmt.Errorf("%w: compact stripe record", ErrInvalidWrite)
		}
	}
	if unplaced {
		return planner.ExtractUnplaced(records)
	}
	return planner.Extract(records)
}

// BuildCompactPrimaryStripePayloadWithDict builds a VCS1 stripe payload for
// records using optional table dictionary dict.
func BuildCompactPrimaryStripePayloadWithDict(
	records []CommonPrimaryLeafRecord,
	planner *UnifiedLeafPlanner,
	s *CompactStripeBuildScratch,
	dict *tabledict.TableDict,
) ([]byte, error) {
	if err := PrepareCompactPrimaryStripe(records, planner, false); err != nil {
		return nil, err
	}
	return BuildPreparedCompactPrimaryStripePayloadRows(len(records), planner, s, dict)
}

// EncodeCompactPrimaryStripePayload frames and CRC-32C-seals payloadBytes into
// dst under header without zeroing the overwritten payload bytes.
func EncodeCompactPrimaryStripePayload(
	dst []byte,
	header CommonPrimaryLeafHeader,
	payloadBytes []byte,
) ([]byte, error) {
	extent := int(header.PageSize)
	logicalID, logicalOK := CommonPrimaryLeafLogicalID(header.Bucket)
	if !logicalOK || header.StoreID == ([16]byte{}) || header.Generation == 0 ||
		extent < int(storeframe.PhysicalPageQuantum) || extent%int(storeframe.PhysicalPageQuantum) != 0 ||
		extent > int(storeframe.MaxPhysicalPageSize) || len(dst) < extent ||
		len(payloadBytes) > extent-storeframe.PageHeaderSize-storeframe.PageTrailerSize {
		return nil, fmt.Errorf("%w: compact stripe page", ErrInvalidWrite)
	}
	payload, err := storeframe.InitPage(dst[:extent], storeframe.PageHeader{
		StoreID: header.StoreID, Generation: header.Generation,
		LogicalID: logicalID, PageSize: header.PageSize,
		PayloadLength: uint32(len(payloadBytes)), Kind: storeframe.PagePrimaryLeaf,
	})
	if err != nil {
		return nil, err
	}
	copy(payload, payloadBytes)
	page := dst[:extent]
	if _, err := storeframe.SealInitializedPage(page); err != nil {
		return nil, err
	}
	return page, nil
}

// EncodeSmallestCompactPrimaryStripe seals payload in its smallest size class.
func EncodeSmallestCompactPrimaryStripe(
	dst []byte, header CommonPrimaryLeafHeader, payload []byte,
) ([]byte, error) {
	need := storeframe.PageHeaderSize + len(payload) + storeframe.PageTrailerSize
	extent := compactprimary.StripeExtentClass(need)
	if extent > CommonPrimaryLeafMaxExtentBytes {
		return nil, ErrCommonPrimaryLeafFull
	}
	if extent > len(dst) {
		return nil, fmt.Errorf("%w: compact fold destination", ErrInvalidWrite)
	}
	header.PageSize = uint32(extent)
	return EncodeCompactPrimaryStripePayload(dst[:extent], header, payload)
}

// SealPlannedCompactPrimaryStripe writes a planned unplaced payload whose row
// count exceeds CommonPrimaryLeafWideSlots.
func SealPlannedCompactPrimaryStripe(
	dst []byte, header CommonPrimaryLeafHeader, payload []byte, rows int,
) ([]byte, error) {
	if rows <= CommonPrimaryLeafWideSlots || len(payload) == 0 {
		return nil, fmt.Errorf("%w: planned leaf rows", ErrInvalidWrite)
	}
	return EncodeSmallestCompactPrimaryStripe(dst, header, payload)
}

// CloneCompactPrimaryStripeGeneration copies an unchanged compact leaf into
// another COW generation and reseals it.
func CloneCompactPrimaryStripeGeneration(
	dst, src []byte,
	generation uint64,
) ([]byte, error) {
	header, _, err := storeframe.OpenPage(src)
	if err != nil || header.Kind != storeframe.PagePrimaryLeaf ||
		PrimaryLeafClass(src) != CommonPrimaryLeafCompact ||
		generation == 0 || generation == header.Generation || generation >= uint64(1)<<48 ||
		len(dst) < len(src) || BytesOverlap(dst, src) {
		return nil, fmt.Errorf("%w: compact generation clone", ErrInvalidWrite)
	}
	page := dst[:len(src)]
	copy(page, src)
	binary.LittleEndian.PutUint64(page[24:32], generation)
	if _, err := storeframe.SealPage(page); err != nil {
		return nil, err
	}
	return page, nil
}
