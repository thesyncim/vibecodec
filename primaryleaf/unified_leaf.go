package primaryleaf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
	"github.com/thesyncim/vibejson/x/byteview"
	"github.com/thesyncim/vibejson/x/canonical"
	"github.com/thesyncim/vibekit/bytemap"
	"github.com/thesyncim/vibemem/memlife"
)

const (
	// commonPrimaryUnifiedHeaderBytes frames the unified sections used by the
	// leaf-planning byte estimator.
	commonPrimaryUnifiedHeaderBytes = 16

	// unifiedTokenDictLimit caps dictionary ids in the leaf-planning estimator.
	unifiedTokenDictLimit = 128
	// unifiedTokenShortMax bounds inline short literal lengths for scalar patch
	// token-width classification.
	unifiedTokenShortMax = 120

	// unifiedMaxTemplates caps template ids at the values a row's leading byte
	// can name without colliding with the trivial tag.
	unifiedMaxTemplates = 255
	// unifiedNarrowExtentMaxRows caps rows in a 4 KiB extent so 1-byte select
	// checkpoints cannot overflow.
	unifiedNarrowExtentMaxRows = 240

	vrt1TupleHeaderBytes = 8
	// unifiedRowInWholeHeap is the heapOff of a row whose spans address the
	// heap as a whole. It has no spelling of its own.
	unifiedRowInWholeHeap = -2
)

// PrimaryGraphRecord is one immutable key/value row supplied to bulk graph
// planning. Both strings are zero-copy immutable views borrowed until the
// planner finishes.
type PrimaryGraphRecord struct {
	Key   string
	Value string
}

// BorrowPrimaryGraphRecord forms one immutable, allocation-free descriptor.
// The caller must keep key/value live and unchanged while the descriptor is in use.
func BorrowPrimaryGraphRecord(key, value []byte) PrimaryGraphRecord {
	return PrimaryGraphRecord{Key: byteview.String(key), Value: byteview.String(value)}
}

// KeyBytes returns a zero-copy byte slice view of r.Key.
func (r PrimaryGraphRecord) KeyBytes() []byte { return byteview.Bytes(r.Key) }

// ValueBytes returns a zero-copy byte slice view of r.Value.
func (r PrimaryGraphRecord) ValueBytes() []byte { return byteview.Bytes(r.Value) }

// UnifiedLeafRow is the per-row plan extracted once per window: where the
// canonical spelling lives (aliased from the input when already canonical,
// otherwise in the planner heap), the row's hole spans within that spelling,
// its shape, and the typed token-stream cost without dictionary participation.
type UnifiedLeafRow struct {
	HeapOff      int32 // -1: canonical bytes alias the input record
	Length       int32
	SpanStart    int32
	SpanEnd      int32
	Shape        int32 // -1 for overflow rows, which carry no canonical bytes
	TokensNoDict int32
}

// UnifiedLeafShape is one distinct skeleton in the current window,
// content-addressed by its static segments.
type UnifiedLeafShape struct {
	FirstRow    int
	Holes       int
	StaticBytes int
	// EntryBytes is the template-entry cost 8 + (Holes+1)*4 + StaticBytes.
	EntryBytes int
	// Template is the stored entry of a shape taken over from an encoded leaf.
	// FirstRow then holds no canonical text.
	Template []byte
}

// UnifiedPrefixPlan is the deterministic derivation for one row prefix: which
// shapes template, in which id order, with which dictionary, and how many
// bytes each section and the heap take.
type UnifiedPrefixPlan struct {
	Count           int
	Templated       []int32 // shape -> template id, -1 when trivial/absent
	TemplateShapes  []int   // template id -> shape
	TemplateBytes   int     // directory + entries
	DictionaryBytes int     // directory + spellings
	HeapBytes       int     // keys (with escape bytes) + row bodies
	ContentBytes    int     // header + sections + heap
	TrivialRows     int
	LiveRows        int
}

// UnifiedLeafPlanner holds the reusable scratch needed to extract canonical
// rows, deduplicate structural templates, select dictionaries, and plan
// unified primary leaves without per-leaf allocation churn.
//
// It is deliberately free of compact-stripe/merge scratch so higher layers
// can embed or compose it without creating import or layering cycles.
type UnifiedLeafPlanner struct {
	IndexStore   []vibejson.IndexEntry
	WS           CanonicalWorkspace
	OpaqueValues bool
	vrt1Shape    int

	TypedDocument func(dst, row []byte) ([]byte, error)
	Heap          []byte
	Spans         []UnifiedTokenSpan
	Rows          []UnifiedLeafRow
	Shapes        []UnifiedLeafShape
	Records       []CommonPrimaryLeafRecord
	GraphRecords  []PrimaryGraphRecord
	GraphPlaced   bool
	Unplaced      bool
	Plan          UnifiedPrefixPlan
	ShapeRows     []int32
	ShapeSavings  []int64
	Counts        bytemap.Table[int]
	Dictionary    []DictionaryCandidate
	DictionaryID  bytemap.Table[uint8]
	PatchValues   []PrimaryPatchValueDelta
	PatchInteger  [24]byte

	// Optional bulk-ingest hints consumed by ExtractRows / ExtractRow.
	BulkCanonical     bool
	BulkShapeOn       bool
	BulkShapeHoles    int
	BulkShapeStatic   int
	BulkShapeSegLens  []uint16
	BulkShapeHoleLens []uint16

	// Optional summary callback invoked for each canonicalized inline JSON row.
	// Return nil when summaries are disabled.
	OnSummaryRow func(raw []byte) error
	// Optional callbacks invoked when extraction resets or encounters overflow.
	OnSummaryReset      func()
	OnSummaryInvalidate func()
}

// NewUnifiedLeafPlanner returns a planner with modest starting scratch.
func NewUnifiedLeafPlanner() *UnifiedLeafPlanner {
	return &UnifiedLeafPlanner{
		IndexStore: make([]vibejson.IndexEntry, 0, 64),
	}
}

// SetOpaqueValues configures the planner to treat every inline value as an
// uninterpreted byte string. Call it only while the planner is idle.
func (b *UnifiedLeafPlanner) SetOpaqueValues(enabled bool) {
	b.OpaqueValues = enabled
}

// SetTypedDocument makes the planner store VRT1 tuples as the documents that
// render returns, appended to dst. Without it tuples share one raw column.
func (b *UnifiedLeafPlanner) SetTypedDocument(render func(dst, row []byte) ([]byte, error)) {
	b.TypedDocument = render
}

// SetBulkCanonical marks incoming rows as already validated canonical JSON
// during bulk sorted ingest so ExtractRow skips IndexIsCanonicalValidatedTape
// while still running full JSON tape building and UTF-8 validation.
func (b *UnifiedLeafPlanner) SetBulkCanonical(enabled bool) {
	b.BulkCanonical = enabled
}

// SetBulkFixedSchema supplies precomputed static-segment and per-row hole
// lengths for a single sorted-key canonical JSON shape during bulk sorted
// ingest. Passing holes <= 0 clears the hint.
func (b *UnifiedLeafPlanner) SetBulkFixedSchema(holes, staticBytes int, segLens, holeLens []uint16) {
	if b == nil {
		return
	}
	if holes <= 0 || len(segLens) != holes+1 {
		b.BulkShapeOn = false
		b.BulkShapeHoles = 0
		b.BulkShapeStatic = 0
		b.BulkShapeSegLens = nil
		b.BulkShapeHoleLens = nil
		return
	}
	b.BulkShapeOn = true
	b.BulkShapeHoles = holes
	b.BulkShapeStatic = staticBytes
	b.BulkShapeSegLens = segLens
	b.BulkShapeHoleLens = holeLens
}

// IsVRT1Row reports whether src starts with a VRT1 binary tuple header.
func IsVRT1Row(src []byte) bool {
	return len(src) >= vrt1TupleHeaderBytes &&
		src[0] == 'V' && src[1] == 'R' && src[2] == 'T' && src[3] == '1' && src[4] == 1
}

// AppendHoleSpans extracts the ordered scalar-leaf spans of one canonical
// document from its tape.
func AppendHoleSpans(dst []UnifiedTokenSpan, index vibejson.Index) []UnifiedTokenSpan {
	return canonical.AppendHoleSpans(dst, index)
}

// CanonicalOf resolves row i's canonical spelling against the planner heap or
// the borrowed input record it aliases.
func (b *UnifiedLeafPlanner) CanonicalOf(i int) []byte {
	row := &b.Rows[i]
	if row.HeapOff < 0 {
		if row.HeapOff == unifiedRowInWholeHeap {
			return b.Heap
		}
		return b.InlineValueAt(i)[:row.Length]
	}
	return b.Heap[row.HeapOff : int(row.HeapOff)+int(row.Length)]
}

// KeyAt returns the key bytes for row i.
func (b *UnifiedLeafPlanner) KeyAt(i int) []byte {
	if b.GraphRecords != nil {
		return b.GraphRecords[i].KeyBytes()
	}
	return b.Records[i].Key
}

// InlineValueAt returns the inline value bytes for row i.
func (b *UnifiedLeafPlanner) InlineValueAt(i int) []byte {
	if b.GraphRecords != nil {
		return b.GraphRecords[i].ValueBytes()
	}
	return b.Records[i].Value.Inline
}

// OverflowAt returns the overflow reference for row i, if any.
func (b *UnifiedLeafPlanner) OverflowAt(i int) (storeframe.PageRef, bool) {
	if b.GraphRecords != nil {
		return storeframe.PageRef{}, false
	}
	value := b.Records[i].Value
	return value.Overflow, value.IsOverflow()
}

// SlotAt returns the posting-stable slot for row i.
func (b *UnifiedLeafPlanner) SlotAt(i int) uint8 {
	if b.GraphRecords != nil {
		if b.GraphPlaced {
			return uint8(i)
		}
		return 0
	}
	if b.Unplaced {
		return 0
	}
	return b.Records[i].Slot
}

// BuildIndex builds a tape over src, growing the reusable entry storage on
// ErrIndexFull.
func (b *UnifiedLeafPlanner) BuildIndex(src []byte) (vibejson.Index, error) {
	for {
		index, err := vibejson.BuildIndex(src, b.IndexStore[:cap(b.IndexStore)])
		if err == nil {
			b.IndexStore = index.Entries
			return index, nil
		}
		if !errors.Is(err, document.ErrIndexFull) {
			return vibejson.Index{}, err
		}
		grown := cap(b.IndexStore) * 2
		if grown < 64 {
			grown = 64
		}
		b.IndexStore = make([]vibejson.IndexEntry, 0, grown)
	}
}

// CanonicalSpanIndex reuses the planner's tape, canonical workspace, and span
// storage to certify one already-canonical document.
func (b *UnifiedLeafPlanner) CanonicalSpanIndex(
	src []byte,
) (CanonicalSpanIndex, bool, error) {
	if b == nil || b.OpaqueValues || len(src) == 0 || IsVRT1Row(src) {
		return CanonicalSpanIndex{}, false, nil
	}
	index, err := b.BuildIndex(src)
	if err != nil {
		return CanonicalSpanIndex{}, false, err
	}
	b.Spans = slices.Grow(b.Spans[:0], len(index.Entries))[:0]
	cert, ok := CanonicalSpanIndexOf(index, &b.WS, b.Spans)
	if !ok {
		return CanonicalSpanIndex{}, false, nil
	}
	b.Spans = cert.Spans()
	return cert, true, nil
}

// ShapeEqual reports whether rows a and bi share one skeleton: identical hole
// counts and identical static bytes between (and around) the holes.
func (b *UnifiedLeafPlanner) ShapeEqual(a, bi int) bool {
	ra, rb := &b.Rows[a], &b.Rows[bi]
	ca, cb := b.CanonicalOf(a), b.CanonicalOf(bi)
	aSpans, bSpans := b.Spans[ra.SpanStart:ra.SpanEnd], b.Spans[rb.SpanStart:rb.SpanEnd]
	if len(aSpans) != len(bSpans) {
		return false
	}
	pa, pb := uint32(0), uint32(0)
	for i := 0; i <= len(aSpans); i++ {
		ea, eb := uint32(len(ca)), uint32(len(cb))
		if i < len(aSpans) {
			ea, eb = aSpans[i].Start, bSpans[i].Start
		}
		if !bytes.Equal(ca[pa:ea], cb[pb:eb]) {
			return false
		}
		if i < len(aSpans) {
			pa, pb = aSpans[i].End, bSpans[i].End
		}
	}
	return true
}

// Extract canonicalizes every record of one window and derives its holes and
// shape. Records are borrowed until the next Extract call.
func (b *UnifiedLeafPlanner) Extract(records []CommonPrimaryLeafRecord) error {
	b.Records = records
	b.GraphRecords = nil
	b.GraphPlaced = false
	b.Unplaced = false
	return b.ExtractRows(len(records))
}

// ExtractUnplaced ignores mutation-record slots and uses implicit lexical rank.
func (b *UnifiedLeafPlanner) ExtractUnplaced(records []CommonPrimaryLeafRecord) error {
	b.Records = records
	b.GraphRecords = nil
	b.GraphPlaced = false
	b.Unplaced = true
	return b.ExtractRows(len(records))
}

// ExtractPrimaryGraph parses graph-builder descriptors directly.
func (b *UnifiedLeafPlanner) ExtractPrimaryGraph(records []PrimaryGraphRecord, placed bool) error {
	b.Records = nil
	b.GraphRecords = records
	b.GraphPlaced = placed
	b.Unplaced = false
	return b.ExtractRows(len(records))
}

// ResetExtractState clears per-window extracted rows, spans, shapes, and heap.
func (b *UnifiedLeafPlanner) ResetExtractState() {
	b.Heap = b.Heap[:0]
	b.Spans = b.Spans[:0]
	b.Rows = b.Rows[:0]
	b.Shapes = b.Shapes[:0]
	b.vrt1Shape = 0
	if b.OnSummaryReset != nil {
		b.OnSummaryReset()
	}
}

// ExtractRows extracts count rows using the currently bound input slice.
func (b *UnifiedLeafPlanner) ExtractRows(count int) error {
	b.Rows = slices.Grow(b.Rows[:0], count)[:0]
	b.ResetExtractState()
	if b.BulkShapeOn && !b.OpaqueValues && b.OnSummaryRow == nil && count > 0 {
		if b.extractRowsFixedSchema(count) {
			return nil
		}
		b.ResetExtractState()
	}
	for i := range count {
		if err := b.extractRow(i, count); err != nil {
			return err
		}
	}
	return nil
}

func (b *UnifiedLeafPlanner) extractRowsFixedSchema(count int) bool {
	holes := b.BulkShapeHoles
	staticBytes := b.BulkShapeStatic
	segLens := b.BulkShapeSegLens
	holeLens := b.BulkShapeHoleLens
	if holes <= 0 || len(segLens) != holes+1 || len(holeLens) < count*holes {
		return false
	}
	b.Spans = slices.Grow(b.Spans[:0], count*holes)[:0]
	hOff := 0
	for i := range count {
		key := b.KeyAt(i)
		inline := b.InlineValueAt(i)
		_, overflow := b.OverflowAt(i)
		if overflow || len(key) == 0 || len(key) > CommonPrimaryLeafMaxKeyBytes ||
			len(inline) == 0 || IsVRT1Row(inline) {
			return false
		}
		if i != 0 && bytes.Compare(b.KeyAt(i-1), key) >= 0 {
			return false
		}
		spanStart := len(b.Spans)
		var pos uint32
		hl := holeLens[hOff : hOff+holes]
		for h := range holes {
			pos += uint32(segLens[h])
			end := pos + uint32(hl[h])
			b.Spans = append(b.Spans, UnifiedTokenSpan{Start: pos, End: end})
			pos = end
		}
		pos += uint32(segLens[holes])
		if pos != uint32(len(inline)) {
			return false
		}
		b.Rows = append(b.Rows, UnifiedLeafRow{
			HeapOff:   -1,
			Length:    int32(len(inline)),
			SpanStart: int32(spanStart),
			SpanEnd:   int32(spanStart + holes),
			Shape:     0,
		})
		hOff += holes
	}
	b.Shapes = append(b.Shapes, UnifiedLeafShape{
		FirstRow:    0,
		Holes:       holes,
		StaticBytes: staticBytes,
		EntryBytes:  8 + (holes+1)*4 + staticBytes,
	})
	return true
}

// ExtractRow extracts row i (out of count total rows) into the planner's
// reusable row, span, shape, and heap buffers. It is exported so higher-level
// merge paths can reuse the canonical extractor without duplicating it.
func (b *UnifiedLeafPlanner) ExtractRow(i, count int) error {
	return b.extractRow(i, count)
}

func (b *UnifiedLeafPlanner) extractRow(i, count int) error {
	key := b.KeyAt(i)
	inline := b.InlineValueAt(i)
	_, overflow := b.OverflowAt(i)
	if len(key) == 0 || len(key) > CommonPrimaryLeafMaxKeyBytes {
		return fmt.Errorf("%w: unified leaf key", ErrInvalidWrite)
	}
	if i != 0 && bytes.Compare(b.KeyAt(i-1), key) >= 0 {
		return fmt.Errorf("%w: unified leaf keys not lexical", ErrInvalidWrite)
	}
	if overflow {
		b.Rows = append(b.Rows, UnifiedLeafRow{HeapOff: -1, Shape: -1})
		if b.OnSummaryInvalidate != nil {
			b.OnSummaryInvalidate()
		}
		return nil
	}
	if len(inline) == 0 {
		return fmt.Errorf("%w: unified leaf empty value", ErrInvalidWrite)
	}
	heapOff := -1
	if b.TypedDocument != nil && !b.OpaqueValues && IsVRT1Row(inline) {
		start := len(b.Heap)
		if heap, err := b.TypedDocument(b.Heap, inline); err == nil {
			b.Heap, heapOff = heap, start
			inline = heap[start:len(heap):len(heap)]
		}
	}
	if b.OpaqueValues || IsVRT1Row(inline) {
		if len(inline) > math.MaxInt32 {
			return fmt.Errorf("%w: opaque unified leaf value", ErrInvalidWrite)
		}
		row := UnifiedLeafRow{
			HeapOff:      -1,
			Length:       int32(len(inline)),
			SpanStart:    int32(len(b.Spans)),
			TokensNoDict: math.MaxInt32,
		}
		b.Spans = append(b.Spans, UnifiedTokenSpan{Start: 0, End: uint32(len(inline))})
		row.SpanEnd = int32(len(b.Spans))
		b.Rows = append(b.Rows, row)
		at := len(b.Rows) - 1
		if b.OpaqueValues {
			if len(b.Shapes) == 0 {
				b.Shapes = append(b.Shapes, UnifiedLeafShape{
					FirstRow:   at,
					Holes:      1,
					EntryBytes: 8 + 2*4,
				})
			}
			b.Rows[at].Shape = 0
			return nil
		}
		shapeIdx := b.vrt1Shape - 1
		if shapeIdx < 0 || shapeIdx >= len(b.Shapes) || b.Shapes[shapeIdx].Holes != 1 || b.Shapes[shapeIdx].StaticBytes != 0 {
			shapeIdx = len(b.Shapes)
			b.Shapes = append(b.Shapes, UnifiedLeafShape{
				FirstRow:   at,
				Holes:      1,
				EntryBytes: 8 + 2*4,
			})
			b.vrt1Shape = shapeIdx + 1
		}
		b.Rows[at].Shape = int32(shapeIdx)
		return nil
	}
	index, err := b.BuildIndex(inline)
	if err != nil {
		return err
	}
	canonicalInput := b.BulkCanonical && heapOff < 0
	if !canonicalInput {
		canonicalInput = IndexIsCanonicalValidatedTape(index, &b.WS)
	}
	if b.OnSummaryRow != nil {
		if err := b.OnSummaryRow(inline); err != nil {
			return err
		}
	}
	row := UnifiedLeafRow{HeapOff: int32(heapOff)}
	if canonicalInput {
		row.Length = int32(len(inline))
	} else {
		off := len(b.Heap)
		b.Heap, err = AppendCanonicalIndexed(b.Heap, index, &b.WS)
		if err != nil {
			return err
		}
		row.HeapOff = int32(off)
		row.Length = int32(len(b.Heap) - off)
		index, err = b.BuildIndex(b.Heap[off:len(b.Heap):len(b.Heap)])
		if err != nil {
			return err
		}
	}
	if len(b.Spans) == 0 && cap(b.Spans) < count {
		width := min(32, (len(index.Entries)+1)/2)
		b.Spans = slices.Grow(b.Spans, count*width)
	}
	row.SpanStart = int32(len(b.Spans))
	b.Spans = AppendHoleSpans(b.Spans, index)
	row.SpanEnd = int32(len(b.Spans))
	canon := inline
	if row.HeapOff >= 0 {
		canon = b.Heap[row.HeapOff : int(row.HeapOff)+int(row.Length)]
	}
	tokens := 0
	staticBytes := int(row.Length)
	for _, span := range b.Spans[row.SpanStart:row.SpanEnd] {
		cost, _ := ScalarPatchValueClass(canon[span.Start:span.End])
		tokens += cost
		staticBytes -= int(span.End - span.Start)
	}
	row.TokensNoDict = int32(tokens)
	b.Rows = append(b.Rows, row)
	at := len(b.Rows) - 1
	shape := b.FindShape(at)
	if shape < 0 {
		holes := int(row.SpanEnd - row.SpanStart)
		b.Shapes = append(b.Shapes, UnifiedLeafShape{
			FirstRow:    at,
			Holes:       holes,
			StaticBytes: staticBytes,
			EntryBytes:  8 + (holes+1)*4 + staticBytes,
		})
		shape = len(b.Shapes) - 1
	}
	b.Rows[at].Shape = int32(shape)
	return nil
}

// FindShape returns the shape row at belongs to, or -1 for a new one.
func (b *UnifiedLeafPlanner) FindShape(at int) int {
	for s := range b.Shapes {
		shape := &b.Shapes[s]
		if shape.Template != nil && b.RowMatchesTemplate(at, shape) ||
			shape.Template == nil && b.ShapeEqual(shape.FirstRow, at) {
			return s
		}
	}
	return -1
}

// RowMatchesTemplate reports whether row at has the static bytes of a stored
// template.
func (b *UnifiedLeafPlanner) RowMatchesTemplate(at int, shape *UnifiedLeafShape) bool {
	row := &b.Rows[at]
	canon := b.CanonicalOf(at)
	spans := b.Spans[row.SpanStart:row.SpanEnd]
	if len(spans) != shape.Holes {
		return false
	}
	if len(shape.Template) < 8+(shape.Holes+1)*4 {
		return false
	}
	ends := shape.Template[8:]
	static := ends[(shape.Holes+1)*4:]
	canonicalPrevious, staticPrevious := uint32(0), uint32(0)
	for i := 0; i <= len(spans); i++ {
		canonicalEnd := uint32(len(canon))
		if i < len(spans) {
			canonicalEnd = spans[i].Start
		}
		staticEnd := binary.LittleEndian.Uint32(ends[i*4:])
		if uint64(staticEnd) > uint64(len(static)) || staticEnd < staticPrevious {
			return false
		}
		if !bytes.Equal(canon[canonicalPrevious:canonicalEnd], static[staticPrevious:staticEnd]) {
			return false
		}
		if i < len(spans) {
			canonicalPrevious = spans[i].End
		}
		staticPrevious = staticEnd
	}
	return true
}

const (
	unifiedBuilderPoolMaxBytes  = 512 << 10
	unifiedBuilderPoolMaxSpans  = 1 << 17
	unifiedBuilderPoolMaxTable  = 65536
	unifiedBuilderPoolMaxShapes = 4096
)

var unifiedLeafPlannerPool = memlife.NewPool(
	NewUnifiedLeafPlanner,
	(*UnifiedLeafPlanner).ResetForPool,
)

// AcquireUnifiedLeafPlanner retrieves a pooled planner.
func AcquireUnifiedLeafPlanner() *UnifiedLeafPlanner {
	return unifiedLeafPlannerPool.Get()
}

// ReleaseUnifiedLeafPlanner returns a planner to the pool if its retained
// scratch stays within the bounded ceiling.
func ReleaseUnifiedLeafPlanner(b *UnifiedLeafPlanner) {
	if b != nil {
		unifiedLeafPlannerPool.Put(b)
	}
}

// ResetForPool clears planner state and reports whether its backing capacity
// remains within pool retention limits.
func (b *UnifiedLeafPlanner) ResetForPool() bool {
	if b.Counts.SlotCount() > unifiedBuilderPoolMaxTable || b.Counts.ArenaBytes() > unifiedBuilderPoolMaxBytes ||
		b.DictionaryID.SlotCount() > unifiedBuilderPoolMaxTable || b.DictionaryID.ArenaBytes() > unifiedBuilderPoolMaxBytes {
		return false
	}
	if cap(b.Heap) > unifiedBuilderPoolMaxBytes ||
		cap(b.Spans) > unifiedBuilderPoolMaxSpans ||
		cap(b.Rows) > compactprimary.StripeMaxRows ||
		cap(b.Shapes) > unifiedBuilderPoolMaxShapes ||
		cap(b.Records) > compactprimary.StripeMaxRows ||
		b.WS.CapacityBytes() > unifiedBuilderPoolMaxBytes+16384*24 {
		return false
	}
	b.IndexStore = memlife.ResetSlice(b.IndexStore[:cap(b.IndexStore)], 16384)
	b.OpaqueValues = false
	b.vrt1Shape = 0
	b.TypedDocument = nil
	b.Heap = memlife.ReuseBytes(b.Heap, unifiedBuilderPoolMaxBytes)
	b.Spans = memlife.ReuseCap(b.Spans, unifiedBuilderPoolMaxSpans)
	b.Rows = memlife.ReuseCap(b.Rows, compactprimary.StripeMaxRows)
	b.Shapes = memlife.ResetSlice(b.Shapes[:cap(b.Shapes)], unifiedBuilderPoolMaxShapes)
	b.Records = memlife.ResetSlice(b.Records[:cap(b.Records)], compactprimary.StripeMaxRows)
	b.GraphRecords = nil
	b.GraphPlaced = false
	b.Unplaced = false
	b.Plan = UnifiedPrefixPlan{
		Templated:      memlife.ReuseCap(b.Plan.Templated, unifiedBuilderPoolMaxShapes),
		TemplateShapes: memlife.ReuseCap(b.Plan.TemplateShapes, unifiedBuilderPoolMaxShapes),
	}
	b.ShapeRows = memlife.ReuseCap(b.ShapeRows, unifiedBuilderPoolMaxShapes)
	b.ShapeSavings = memlife.ReuseCap(b.ShapeSavings, unifiedBuilderPoolMaxShapes)
	b.Counts.Reset()
	b.Dictionary = memlife.ResetSlice(b.Dictionary[:cap(b.Dictionary)], unifiedBuilderPoolMaxShapes)
	b.DictionaryID.Reset()
	b.PatchValues = memlife.ResetSlice(b.PatchValues[:cap(b.PatchValues)], compactprimary.StripeMaxRows)
	b.BulkCanonical = false
	b.BulkShapeOn = false
	b.BulkShapeHoles = 0
	b.BulkShapeStatic = 0
	b.BulkShapeSegLens = nil
	b.BulkShapeHoleLens = nil
	b.OnSummaryRow = nil
	b.OnSummaryReset = nil
	b.OnSummaryInvalidate = nil
	return true
}

// CapacityBytes reports the retained backing storage reachable from b.
func (b *UnifiedLeafPlanner) CapacityBytes() uint64 {
	if b == nil {
		return 0
	}
	total := uint64(unsafe.Sizeof(*b)) + b.WS.CapacityBytes()
	total += uint64(cap(b.IndexStore)) * uint64(unsafe.Sizeof(vibejson.IndexEntry{}))
	total += uint64(cap(b.Heap))
	total += uint64(cap(b.Spans)) * uint64(unsafe.Sizeof(UnifiedTokenSpan{}))
	total += uint64(cap(b.Rows)) * uint64(unsafe.Sizeof(UnifiedLeafRow{}))
	total += uint64(cap(b.Shapes)) * uint64(unsafe.Sizeof(UnifiedLeafShape{}))
	total += uint64(cap(b.ShapeRows)) * uint64(unsafe.Sizeof(int32(0)))
	total += uint64(cap(b.ShapeSavings)) * uint64(unsafe.Sizeof(int64(0)))
	total += uint64(cap(b.Dictionary)) * uint64(unsafe.Sizeof(DictionaryCandidate{}))
	total += uint64(cap(b.PatchValues)) * uint64(unsafe.Sizeof(PrimaryPatchValueDelta{}))
	return total
}
