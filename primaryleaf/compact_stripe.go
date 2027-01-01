package primaryleaf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/tabledict"
)

const (
	// CompactPrimaryStripeMaxRows is the maximum logical row count in a VCS1 stripe.
	CompactPrimaryStripeMaxRows = compactprimary.StripeMaxRows
	compactPrimaryHeaderBytes   = compactprimary.StripeHeaderBytes
	compactPrimaryShapeHeader   = compactprimary.ShapeHeaderBytes
	compactPrimaryMagic         = compactprimary.StripeMagic
	compactPrimaryHasOverflow   = compactprimary.FlagHasOverflow
	compactPrimaryHasStamps     = compactprimary.FlagHasStamps
	compactPrimaryHasUnion      = compactprimary.FlagHasUnion
	compactPrimaryHasStructural = compactprimary.FlagHasStructural
	compactPrimaryHasTableDict  = compactprimary.FlagHasTableDict
	compactPrimaryHasVCC1       = compactprimary.FlagHasVCC1
	compactShapeDictTpl         = compactprimary.ShapeDictTpl
)

// CompactPrimaryStripeView is a zero-copy read view over a validated VCS1
// compact primary stripe payload (and optional enclosing page slice for COW
// cloning and patching).
//
// Struct fields are private so callers cannot construct unvalidated views;
// open instances via OpenCompactPrimaryStripe*, ValidateCompactPrimaryStripeLoaded,
// AdmittedCompactPrimaryStripe*, or StripeHeaderData.MaterializeInto.
type CompactPrimaryStripeView struct {
	header       CommonPrimaryLeafHeader
	page         []byte
	payload      []byte
	rows         int
	shapeCount   int
	shapeWidth   int
	key          compactstream.View
	shapeCodes   []byte
	rankTable    []byte
	shapeDir     []byte
	slots        []byte
	overflow     []byte
	overflowRef  []byte
	shapeData    []byte
	shapeStart   int
	summaryRaw   []byte
	summaryCount int
	stamps       compactprimary.StampView
	stamped      bool
	hasUnion     bool
	hasTableDict bool
	dict         *tabledict.TableDict
	stampBytes   int
}

// StripeHeaderData holds pointer-free pre-parsed geometry and key-stream
// metadata for one immutable page-cache frame. Every slice returned by
// MaterializeInto is re-sliced directly from the caller's live payload so
// cached entries hold zero heap pointers and never alias recycled page buffers.
type StripeHeaderData struct {
	Valid        bool
	Epoch        uint64
	StoreID      [16]byte
	LogicalID    uint64
	Generation   uint64
	PageSize     uint32
	PayloadLen   uint32
	Bucket       BucketID
	Rows         uint32
	ShapeCount   uint32
	ShapeWidth   uint32
	SlotOff      uint32
	SlotLen      uint32
	OverflowOff  uint32
	OverflowLen  uint32
	OverRefOff   uint32
	OverRefLen   uint32
	ShapeCodeOff uint32
	ShapeCodeLen uint32
	RankOff      uint32
	RankLen      uint32
	ShapeStart   uint32
	ShapeLen     uint32
	SummaryOff   uint32
	SummaryLen   uint32
	SummaryCount uint32
	StampBytes   uint32
	Stamped      bool
	HasUnion     bool
	KeyKind      uint8
	KeyWidth     uint8
	KeyCount     uint32
	KeyDictCount uint32
	KeyEncoded   uint32
	KeyDirOff    uint32
	KeyDirLen    uint32
	KeyDictOff   uint32
	KeyDictLen   uint32
	KeyDataOff   uint32
	KeyDataLen   uint32
	StampBase    RowStamp
	StampWallW   uint32
	StampLogW    uint32
	StampIdxW    uint32
	StampEntries uint32
	StampWallOff uint32
	StampWallLen uint32
	StampLogOff  uint32
	StampLogLen  uint32
	StampIdxOff  uint32
	StampIdxLen  uint32
}

// Matches reports whether cached entry e matches the frame epoch, page header,
// payload length, store ID, and bucket.
func (e *StripeHeaderData) Matches(
	epoch uint64,
	pageHeader storeframe.PageHeader,
	payloadLen int,
	storeID [16]byte,
	bucket BucketID,
) bool {
	return e != nil &&
		e.Valid &&
		e.Epoch == epoch &&
		e.StoreID == storeID &&
		e.LogicalID == pageHeader.LogicalID &&
		e.Generation == pageHeader.Generation &&
		e.PageSize == pageHeader.PageSize &&
		e.PayloadLen == uint32(payloadLen) &&
		e.Bucket == bucket
}

// MaterializeInto reconstructs v from cached geometry e and the caller's live
// payload slice without allocating or re-parsing headers.
func (e *StripeHeaderData) MaterializeInto(
	v *CompactPrimaryStripeView,
	payload []byte,
	pageHeader storeframe.PageHeader,
	storeID [16]byte,
	bucket BucketID,
) {
	p := payload[:e.PayloadLen]
	v.header = CommonPrimaryLeafHeader{
		StoreID:    storeID,
		Generation: pageHeader.Generation,
		Bucket:     bucket,
		PageSize:   pageHeader.PageSize,
	}
	v.payload = p
	v.rows = int(e.Rows)
	v.shapeCount = int(e.ShapeCount)
	v.shapeWidth = int(e.ShapeWidth)
	v.key = compactstream.NewView(
		e.KeyKind,
		e.KeyWidth,
		int(e.KeyCount),
		int(e.KeyDictCount),
		p[e.KeyDirOff:e.KeyDirOff+e.KeyDirLen],
		p[e.KeyDictOff:e.KeyDictOff+e.KeyDictLen],
		p[e.KeyDataOff:e.KeyDataOff+e.KeyDataLen],
		int(e.KeyEncoded),
		nil,
	)
	v.slots = p[e.SlotOff : e.SlotOff+e.SlotLen]
	v.overflow = p[e.OverflowOff : e.OverflowOff+e.OverflowLen]
	v.overflowRef = p[e.OverRefOff : e.OverRefOff+e.OverRefLen]
	v.shapeCodes = p[e.ShapeCodeOff : e.ShapeCodeOff+e.ShapeCodeLen]
	v.rankTable = p[e.RankOff : e.RankOff+e.RankLen]
	v.shapeDir = p[compactPrimaryHeaderBytes : compactPrimaryHeaderBytes+4*e.ShapeCount]
	v.shapeData = p[e.ShapeStart : e.ShapeStart+e.ShapeLen]
	v.shapeStart = int(e.ShapeStart)
	v.summaryRaw = p[e.SummaryOff : e.SummaryOff+e.SummaryLen]
	v.summaryCount = int(e.SummaryCount)
	v.hasUnion = e.HasUnion
	v.stampBytes = int(e.StampBytes)
	if e.Stamped {
		v.stamped = true
		v.stamps = compactprimary.NewStampView(
			compactprimary.RowStamp(e.StampBase),
			int(e.StampWallW),
			int(e.StampLogW),
			int(e.StampIdxW),
			int(e.StampEntries),
			p[e.StampWallOff:e.StampWallOff+e.StampWallLen],
			p[e.StampLogOff:e.StampLogOff+e.StampLogLen],
			p[e.StampIdxOff:e.StampIdxOff+e.StampIdxLen],
		)
	}
}

// BuildStripeHeaderData extracts pointer-free cacheable geometry from a
// validated CompactPrimaryStripeView. Table-dictionary stripes return false
// because they require a live *tabledict.TableDict.
func BuildStripeHeaderData(
	epoch uint64,
	payload []byte,
	pageHeader storeframe.PageHeader,
	storeID [16]byte,
	bucket BucketID,
	v *CompactPrimaryStripeView,
) (StripeHeaderData, bool) {
	if v == nil || v.hasTableDict || len(payload) < compactPrimaryHeaderBytes {
		return StripeHeaderData{}, false
	}
	kOff := compactPrimaryHeaderBytes + 4*v.shapeCount
	kDirOff := kOff + compactstream.HeaderBytes
	kDirLen := len(v.key.DictDir())
	kDictOff := kDirOff + kDirLen
	kDictLen := len(v.key.DictData())
	kDataOff := kDictOff + kDictLen
	kDataLen := len(v.key.Data())
	slotOff := kOff + v.key.Encoded()
	slotLen := len(v.slots)
	ovOff := slotOff + slotLen
	ovLen := len(v.overflow)
	ovRefOff := ovOff + ovLen
	ovRefLen := len(v.overflowRef)
	scOff := ovRefOff + ovRefLen
	scLen := len(v.shapeCodes)
	rkOff := scOff + scLen
	rkLen := len(v.rankTable)
	smOff := v.shapeStart + len(v.shapeData)
	smLen := len(v.summaryRaw)
	if kDataOff+kDataLen != slotOff || rkOff+rkLen != v.shapeStart || smOff+smLen+v.stampBytes != len(payload) {
		return StripeHeaderData{}, false
	}
	var wOff, wLen, lOff, lLen, iOff, iLen int
	if v.stamped {
		body := len(payload) - v.stampBytes + compactprimary.StampHeaderBytes
		if v.stamps.Entries() != 0 {
			body += 2
		}
		wOff, wLen = body, len(v.stamps.Walls())
		lOff, lLen = wOff+wLen, len(v.stamps.Logicals())
		iOff, iLen = lOff+lLen, len(v.stamps.Indexes())
		if iOff+iLen != len(payload) {
			return StripeHeaderData{}, false
		}
	}
	e := StripeHeaderData{
		Valid:        true,
		Epoch:        epoch,
		StoreID:      storeID,
		LogicalID:    pageHeader.LogicalID,
		Generation:   pageHeader.Generation,
		PageSize:     pageHeader.PageSize,
		PayloadLen:   uint32(len(payload)),
		Bucket:       bucket,
		Rows:         uint32(v.rows),
		ShapeCount:   uint32(v.shapeCount),
		ShapeWidth:   uint32(v.shapeWidth),
		SlotOff:      uint32(slotOff),
		SlotLen:      uint32(slotLen),
		OverflowOff:  uint32(ovOff),
		OverflowLen:  uint32(ovLen),
		OverRefOff:   uint32(ovRefOff),
		OverRefLen:   uint32(ovRefLen),
		ShapeCodeOff: uint32(scOff),
		ShapeCodeLen: uint32(scLen),
		RankOff:      uint32(rkOff),
		RankLen:      uint32(rkLen),
		ShapeStart:   uint32(v.shapeStart),
		ShapeLen:     uint32(len(v.shapeData)),
		SummaryOff:   uint32(smOff),
		SummaryLen:   uint32(smLen),
		SummaryCount: uint32(v.summaryCount),
		StampBytes:   uint32(v.stampBytes),
		Stamped:      v.stamped,
		HasUnion:     v.hasUnion,
		KeyKind:      v.key.Kind(),
		KeyWidth:     v.key.Width(),
		KeyCount:     uint32(v.key.Count()),
		KeyDictCount: uint32(v.key.DictCount()),
		KeyEncoded:   uint32(v.key.Encoded()),
		KeyDirOff:    uint32(kDirOff),
		KeyDirLen:    uint32(kDirLen),
		KeyDictOff:   uint32(kDictOff),
		KeyDictLen:   uint32(kDictLen),
		KeyDataOff:   uint32(kDataOff),
		KeyDataLen:   uint32(kDataLen),
	}
	if v.stamped {
		e.StampBase = RowStamp(v.stamps.Base())
		e.StampWallW = uint32(v.stamps.WallWidth())
		e.StampLogW = uint32(v.stamps.LogicalWidth())
		e.StampIdxW = uint32(v.stamps.IndexWidth())
		e.StampEntries = uint32(v.stamps.Entries())
		e.StampWallOff = uint32(wOff)
		e.StampWallLen = uint32(wLen)
		e.StampLogOff = uint32(lOff)
		e.StampLogLen = uint32(lLen)
		e.StampIdxOff = uint32(iOff)
		e.StampIdxLen = uint32(iLen)
	}
	return e, true
}

// HasStamps reports whether every row of the stripe carries a stamp.
func (v *CompactPrimaryStripeView) HasStamps() bool { return v != nil && v.stamped }

// HasVCC1 reports whether the stripe carries VCC1 cross-column streams.
func (v *CompactPrimaryStripeView) HasVCC1() bool {
	return v != nil && len(v.payload) >= compactPrimaryHeaderBytes && v.payload[11]&compactPrimaryHasVCC1 != 0
}

// HasUnion reports whether the stripe carries at least one union-template shape.
func (v *CompactPrimaryStripeView) HasUnion() bool { return v != nil && v.hasUnion }

// HasTableDict reports whether the stripe references a table dictionary.
func (v *CompactPrimaryStripeView) HasTableDict() bool { return v != nil && v.hasTableDict }

// Dict returns the table dictionary bound to v, if any.
func (v *CompactPrimaryStripeView) Dict() *tabledict.TableDict {
	if v == nil {
		return nil
	}
	return v.dict
}

// Payload returns the raw VCS1 payload slice backing v.
func (v *CompactPrimaryStripeView) Payload() []byte {
	if v == nil {
		return nil
	}
	return v.payload
}

// Page returns the enclosing page slice when v was opened from a full page.
func (v *CompactPrimaryStripeView) Page() []byte {
	if v == nil {
		return nil
	}
	return v.page
}

// KeyStream returns a copy of v's validated key stream view.
func (v *CompactPrimaryStripeView) KeyStream() compactstream.View {
	if v == nil {
		return compactstream.View{}
	}
	return v.key
}

// ShapeDir returns the raw shape directory slice.
func (v *CompactPrimaryStripeView) ShapeDir() []byte {
	if v == nil {
		return nil
	}
	return v.shapeDir
}

// ShapeData returns the raw shape section bytes.
func (v *CompactPrimaryStripeView) ShapeData() []byte {
	if v == nil {
		return nil
	}
	return v.shapeData
}

// ShapeStart returns the payload offset of the shape section.
func (v *CompactPrimaryStripeView) ShapeStart() int {
	if v == nil {
		return 0
	}
	return v.shapeStart
}

// ShapeCodes returns the packed per-row shape code bitmap.
func (v *CompactPrimaryStripeView) ShapeCodes() []byte {
	if v == nil {
		return nil
	}
	return v.shapeCodes
}

// RankTable returns the packed restart-block shape rank table.
func (v *CompactPrimaryStripeView) RankTable() []byte {
	if v == nil {
		return nil
	}
	return v.rankTable
}

// OverflowBitmap returns the raw overflow row bitmap.
func (v *CompactPrimaryStripeView) OverflowBitmap() []byte {
	if v == nil {
		return nil
	}
	return v.overflow
}

// OverflowRefs returns the raw packed overflow PageRef bytes.
func (v *CompactPrimaryStripeView) OverflowRefs() []byte {
	if v == nil {
		return nil
	}
	return v.overflowRef
}

// SummaryRaw returns the raw trailing summary section bytes.
func (v *CompactPrimaryStripeView) SummaryRaw() []byte {
	if v == nil {
		return nil
	}
	return v.summaryRaw
}

// StampBytes returns the byte length of the trailing stamp section.
func (v *CompactPrimaryStripeView) StampBytes() int {
	if v == nil {
		return 0
	}
	return v.stampBytes
}

// StampAt returns the stamp of the row at rank, or false when the stripe is
// unstamped or rank is out of range.
func (v *CompactPrimaryStripeView) StampAt(rank int) (RowStamp, bool) {
	if v == nil || !v.stamped || rank < 0 || rank >= v.rows {
		return RowStamp{}, false
	}
	return RowStamp(v.stamps.At(rank)), true
}

// KeyIndex returns a compactprimary.KeyIndex wrapping v's key stream and row count.
func (v *CompactPrimaryStripeView) KeyIndex() compactprimary.KeyIndex {
	if v == nil {
		return compactprimary.KeyIndex{}
	}
	return compactprimary.KeyIndex{Key: v.key, Rows: v.rows}
}

// FindKey locates key inside v using compactprimary.KeyIndex.
func (v *CompactPrimaryStripeView) FindKey(key []byte) (int, bool) {
	if v == nil {
		return 0, false
	}
	ki := v.KeyIndex()
	return ki.FindKey(key)
}

// SeekKey returns the rank key has or would have in v, and whether it exists.
func (v *CompactPrimaryStripeView) SeekKey(key []byte) (rank int, found bool) {
	if v == nil {
		return 0, false
	}
	ki := v.KeyIndex()
	return ki.SeekKey(key)
}

// FirstRankFrom returns the first rank with key >= target.
func (v *CompactPrimaryStripeView) FirstRankFrom(key []byte) int {
	if v == nil {
		return 0
	}
	ki := v.KeyIndex()
	return ki.FirstRankFrom(key)
}

// BinarySearchKey searches for key across [minRank, v.Len()).
func (v *CompactPrimaryStripeView) BinarySearchKey(key []byte, minRank int, requireExact bool) (int, bool) {
	if v == nil {
		return 0, false
	}
	ki := v.KeyIndex()
	return ki.BinarySearchKey(key, minRank, requireExact)
}

// OpenCompactPrimaryStripe opens and validates a VCS1 compact primary stripe page.
func OpenCompactPrimaryStripe(
	src []byte,
	storeID [16]byte,
	bucket BucketID,
	expected storeframe.PageRef,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) (CompactPrimaryStripeView, error) {
	return OpenCompactPrimaryStripeWithDict(src, storeID, bucket, expected, selectingGeneration, bounds, nil)
}

// OpenCompactPrimaryStripeWithDict opens and validates a VCS1 compact primary
// stripe page against dict. Fails closed when FlagHasTableDict is set and dict
// is nil or any referenced template/FSST ID is missing or corrupt.
func OpenCompactPrimaryStripeWithDict(
	src []byte,
	storeID [16]byte,
	bucket BucketID,
	expected storeframe.PageRef,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
	dict *tabledict.TableDict,
) (CompactPrimaryStripeView, error) {
	corrupt := func(what string) (CompactPrimaryStripeView, error) {
		return CompactPrimaryStripeView{}, fmt.Errorf("%w: compact stripe %s", ErrCommonPrimaryLeafCorrupt, what)
	}
	if storeID == ([16]byte{}) ||
		!ValidateExpectedRef(expected, bucket, selectingGeneration, bounds) {
		return corrupt("selector")
	}
	pageHeader, payload, err := storeframe.OpenPage(src)
	if err != nil {
		return CompactPrimaryStripeView{}, fmt.Errorf("%w: %w", ErrCommonPrimaryLeafCorrupt, err)
	}
	if !pageHeader.Matches(storeID, expected) || len(payload) < compactPrimaryHeaderBytes ||
		string(payload[:4]) != compactPrimaryMagic {
		return corrupt("identity or magic")
	}
	view, openErr := DecodeCompactStripeWithDict(
		payload, pageHeader, storeID, bucket, bounds, true,
		expected.Offset < bounds.FileEnd, false, dict,
	)
	view.page = src[:pageHeader.PageSize:pageHeader.PageSize]
	return view, openErr
}

// ValidateCompactPrimaryStripeLoaded validates an already CRC-verified compact
// primary stripe payload without re-hashing the page.
func ValidateCompactPrimaryStripeLoaded(
	pageHeader storeframe.PageHeader,
	payload []byte,
	storeID [16]byte,
	bucket BucketID,
	expected storeframe.PageRef,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) error {
	corrupt := func(what string) error {
		return fmt.Errorf("%w: compact stripe %s", ErrCommonPrimaryLeafCorrupt, what)
	}
	if storeID == ([16]byte{}) ||
		!ValidateExpectedRef(expected, bucket, selectingGeneration, bounds) {
		return corrupt("selector")
	}
	if !pageHeader.Matches(storeID, expected) ||
		pageHeader.PayloadLength != uint32(len(payload)) ||
		len(payload) < compactPrimaryHeaderBytes ||
		string(payload[:4]) != compactPrimaryMagic {
		return corrupt("identity or magic")
	}
	_, err := DecodeCompactStripeWithDict(
		payload, pageHeader, storeID, bucket, bounds, true,
		expected.Offset < bounds.FileEnd, false, nil,
	)
	return err
}

// HasValidCompactHeader checks page identity, kind, generation, and VCS1 magic.
func HasValidCompactHeader(pageHeader storeframe.PageHeader, payload []byte, storeID [16]byte, bucket BucketID) bool {
	logicalID, logicalOK := CommonPrimaryLeafLogicalID(bucket)
	return logicalOK && pageHeader.StoreID == storeID &&
		pageHeader.LogicalID == logicalID && pageHeader.Kind == storeframe.PagePrimaryLeaf &&
		pageHeader.Generation != 0 && len(payload) >= compactPrimaryHeaderBytes &&
		string(payload[:4]) == compactPrimaryMagic
}

// AdmittedCompactPrimaryStripe opens a page already selected and checksum-
// admitted by a page cache.
func AdmittedCompactPrimaryStripe(
	src []byte,
	storeID [16]byte,
	bucket BucketID,
) (CompactPrimaryStripeView, bool) {
	pageHeader, payload, err := storeframe.OpenPage(src)
	if err != nil || !HasValidCompactHeader(pageHeader, payload, storeID, bucket) {
		return CompactPrimaryStripeView{}, false
	}
	view, err := DecodeCompactStripeWithDict(
		payload, pageHeader, storeID, bucket, CommonPrimaryLeafBounds{}, false, false, false, nil,
	)
	view.page = src[:pageHeader.PageSize:pageHeader.PageSize]
	return view, err == nil
}

// AdmittedCachedCompactPrimaryStripe opens a payload whose enclosing page was
// already checksum- and identity-validated by a page cache.
func AdmittedCachedCompactPrimaryStripe(
	pageHeader storeframe.PageHeader,
	payload []byte,
	storeID [16]byte,
	bucket BucketID,
) (CompactPrimaryStripeView, bool) {
	return AdmittedCachedCompactPrimaryStripeChecked(pageHeader, payload, storeID, bucket, false)
}

// AdmittedCachedCompactPrimaryStripeChecked is AdmittedCachedCompactPrimaryStripe
// with an optional checked flag indicating the key stream was already admitted.
func AdmittedCachedCompactPrimaryStripeChecked(
	pageHeader storeframe.PageHeader,
	payload []byte,
	storeID [16]byte,
	bucket BucketID,
	checked bool,
) (CompactPrimaryStripeView, bool) {
	if pageHeader.PayloadLength != uint32(len(payload)) ||
		!HasValidCompactHeader(pageHeader, payload, storeID, bucket) {
		return CompactPrimaryStripeView{}, false
	}
	view, err := DecodeCompactStripeWithDict(
		payload, pageHeader, storeID, bucket, CommonPrimaryLeafBounds{}, false, false, checked, nil,
	)
	return view, err == nil
}

// AdmittedCachedCompactPrimaryStripePage is AdmittedCachedCompactPrimaryStripe
// for callers that also invoke COW page-level operations such as
// PatchCompactPrimaryStripeReplacements.
func AdmittedCachedCompactPrimaryStripePage(
	pageHeader storeframe.PageHeader,
	page []byte,
	storeID [16]byte,
	bucket BucketID,
) (CompactPrimaryStripeView, bool) {
	if int(pageHeader.PageSize) != len(page) ||
		storeframe.PageHeaderSize+int(pageHeader.PayloadLength)+storeframe.PageTrailerSize > len(page) {
		return CompactPrimaryStripeView{}, false
	}
	payloadEnd := storeframe.PageHeaderSize + int(pageHeader.PayloadLength)
	payload := page[storeframe.PageHeaderSize:payloadEnd:payloadEnd]
	view, ok := AdmittedCachedCompactPrimaryStripe(pageHeader, payload, storeID, bucket)
	if !ok {
		return CompactPrimaryStripeView{}, false
	}
	view.page = page[:pageHeader.PageSize:pageHeader.PageSize]
	return view, true
}

// DecodeCompactStripeWithDict decodes a VCS1 payload and optionally runs full
// structural, key-order, overflow, and summary validation.
func DecodeCompactStripeWithDict(
	payload []byte,
	pageHeader storeframe.PageHeader,
	storeID [16]byte,
	bucket BucketID,
	bounds CommonPrimaryLeafBounds,
	validate, validateOverflowBounds, checked bool,
	dict *tabledict.TableDict,
) (CompactPrimaryStripeView, error) {
	return DecodeCompactStripeWithDictSummary(
		payload, pageHeader, storeID, bucket, bounds, validate, validateOverflowBounds, checked, dict, nil,
	)
}

// DecodeCompactStripeWithDictSummary is DecodeCompactStripeWithDict with an
// optional summary-key validator (required to validate non-empty summaries).
func DecodeCompactStripeWithDictSummary(
	payload []byte,
	pageHeader storeframe.PageHeader,
	storeID [16]byte,
	bucket BucketID,
	bounds CommonPrimaryLeafBounds,
	validate, validateOverflowBounds, checked bool,
	dict *tabledict.TableDict,
	validSummaryKey func(term []byte) bool,
) (CompactPrimaryStripeView, error) {
	corrupt := func(what string) (CompactPrimaryStripeView, error) {
		return CompactPrimaryStripeView{}, fmt.Errorf("%w: compact stripe %s", ErrCommonPrimaryLeafCorrupt, what)
	}
	rows := int(binary.LittleEndian.Uint32(payload[4:]))
	shapeCount := int(binary.LittleEndian.Uint16(payload[8:]))
	shapeWidth := int(payload[10])
	flags := payload[11]
	hasOverflow := flags&compactPrimaryHasOverflow != 0
	hasStamps := flags&compactPrimaryHasStamps != 0
	hasUnion := flags&compactPrimaryHasUnion != 0
	hasTableDict := flags&compactPrimaryHasTableDict != 0
	if hasTableDict && dict == nil {
		return corrupt("missing table dictionary")
	}
	if flags&^(compactPrimaryHasOverflow|compactPrimaryHasStamps|compactPrimaryHasUnion|compactPrimaryHasStructural|compactPrimaryHasTableDict|compactPrimaryHasVCC1) != 0 ||
		rows < 0 || rows > CompactPrimaryStripeMaxRows ||
		(rows == 0 && (shapeCount != 0 || shapeWidth != 0)) ||
		shapeCount > rows ||
		(!hasOverflow && rows != 0 && (shapeCount < 1 ||
			shapeWidth != bits.Len(uint(shapeCount-1)))) ||
		(hasOverflow && (rows == 0 || shapeWidth != bits.Len(uint(shapeCount)))) {
		return corrupt("header geometry")
	}
	keyBytes := int(binary.LittleEndian.Uint32(payload[12:]))
	shapeCodeBytes := int(binary.LittleEndian.Uint32(payload[16:]))
	rankBytes := int(binary.LittleEndian.Uint32(payload[20:]))
	shapeBytes := int(binary.LittleEndian.Uint32(payload[24:]))
	slotBytes := int(binary.LittleEndian.Uint32(payload[28:]))
	summaryCount := int(binary.LittleEndian.Uint16(payload[32:]))
	summaryBytes := int(binary.LittleEndian.Uint32(payload[36:]))
	if binary.LittleEndian.Uint16(payload[34:]) != 0 ||
		summaryCount > storeframe.PageCatalogMaxSkipIndexes ||
		(summaryCount == 0) != (summaryBytes == 0) ||
		summaryBytes > compactprimary.SummaryMaxBytes {
		return corrupt("summary header")
	}
	wantShapeCodes := (rows*shapeWidth + 7) / 8
	restarts := (rows + compactstream.RestartRows - 1) / compactstream.RestartRows
	wantRanks := restarts * shapeCount * 2
	overflowBitmapBytes := 0
	if hasOverflow {
		overflowBitmapBytes = (rows + 7) / 8
	}
	prefix64 := uint64(compactPrimaryHeaderBytes) + uint64(4*shapeCount) +
		uint64(keyBytes) + uint64(slotBytes) + uint64(overflowBitmapBytes)
	if prefix64 > uint64(len(payload)) {
		return corrupt("overflow bitmap bounds")
	}
	overflowBitmap := payload[int(prefix64)-overflowBitmapBytes : int(prefix64)]
	overflowCount := 0
	for _, word := range overflowBitmap {
		overflowCount += bits.OnesCount8(word)
	}
	if hasOverflow && (overflowCount == 0 ||
		rows&7 != 0 && overflowBitmap[len(overflowBitmap)-1]>>uint(rows&7) != 0) {
		return corrupt("overflow bitmap")
	}
	overflowRefBytes := overflowCount * storeframe.PageRefSize
	fixed64 := prefix64 + uint64(overflowRefBytes) +
		uint64(shapeCodeBytes) + uint64(rankBytes) + uint64(shapeBytes) +
		uint64(summaryBytes)
	stampBytes, stampOK := compactprimary.StampSectionBytes(payload, rows, hasStamps, fixed64)
	if !stampOK {
		return corrupt("stamp section")
	}
	fixed64 += uint64(stampBytes)
	if shapeCodeBytes != wantShapeCodes || rankBytes != wantRanks ||
		(slotBytes != 0 && (slotBytes != rows || rows > CommonPrimaryLeafWideSlots)) ||
		fixed64 != uint64(len(payload)) {
		return corrupt("section lengths")
	}
	shapeDir := payload[compactPrimaryHeaderBytes : compactPrimaryHeaderBytes+4*shapeCount]
	cursor := compactPrimaryHeaderBytes + 4*shapeCount
	var key compactstream.View
	rawKey := payload[cursor : cursor+keyBytes]
	if checked {
		var ok bool
		key, ok = compactstream.Admitted(rawKey)
		if !ok {
			return corrupt("key stream")
		}
	} else {
		var err error
		key, err = compactstream.Open(rawKey)
		if err != nil {
			return corrupt("key stream")
		}
	}
	if key.Encoded() != keyBytes || key.Count() != rows ||
		key.Kind() == compactstream.KindRankAffine ||
		key.Kind() == compactstream.KindStructural ||
		key.Kind() == compactstream.KindDictFSST ||
		key.Kind() == compactstream.KindCrossDelta ||
		key.Kind() == compactstream.KindCrossFD {
		return corrupt("key stream")
	}
	cursor += keyBytes
	slots := payload[cursor : cursor+slotBytes]
	cursor += slotBytes
	overflowBitmap = payload[cursor : cursor+overflowBitmapBytes]
	cursor += overflowBitmapBytes
	overflowRefs := payload[cursor : cursor+overflowRefBytes]
	cursor += overflowRefBytes
	shapeCodes := payload[cursor : cursor+shapeCodeBytes]
	cursor += shapeCodeBytes
	rankTable := payload[cursor : cursor+rankBytes]
	cursor += rankBytes
	shapeData := payload[cursor : cursor+shapeBytes]
	summaryRaw := payload[cursor+shapeBytes : len(payload)-stampBytes]
	var stamps compactprimary.StampView
	if hasStamps {
		var ok bool
		if stamps, ok = compactprimary.OpenStamps(payload[len(payload)-stampBytes:], rows); !ok {
			return corrupt("stamp section")
		}
	}
	if err := compactprimary.ValidateSummaries(summaryRaw, summaryCount, validSummaryKey); err != nil {
		return CompactPrimaryStripeView{}, fmt.Errorf("%w: %v", ErrCommonPrimaryLeafCorrupt, err)
	}
	v := CompactPrimaryStripeView{
		header: CommonPrimaryLeafHeader{
			StoreID: storeID, Generation: pageHeader.Generation,
			Bucket: bucket, PageSize: pageHeader.PageSize,
		},
		payload: payload, rows: rows, shapeCount: shapeCount, shapeWidth: shapeWidth,
		key: key, slots: slots, overflow: overflowBitmap, overflowRef: overflowRefs,
		shapeCodes: shapeCodes, rankTable: rankTable,
		shapeDir: shapeDir, shapeData: shapeData, shapeStart: cursor,
		summaryRaw: summaryRaw, summaryCount: summaryCount,
		stamps: stamps, stamped: hasStamps, hasUnion: hasUnion, hasTableDict: hasTableDict, dict: dict, stampBytes: stampBytes,
	}
	if validate {
		if err := v.validate(bounds, validateOverflowBounds); err != nil {
			return CompactPrimaryStripeView{}, err
		}
	}
	return v, nil
}

func (v *CompactPrimaryStripeView) validate(
	bounds CommonPrimaryLeafBounds,
	validateOverflowBounds bool,
) error {
	corrupt := func(what string) error {
		return fmt.Errorf("%w: compact stripe %s", ErrCommonPrimaryLeafCorrupt, what)
	}
	var shapeRowsScratch [64]int
	var shapeRows []int
	if v.shapeCount <= len(shapeRowsScratch) {
		shapeRows = shapeRowsScratch[:v.shapeCount]
	} else {
		shapeRows = make([]int, v.shapeCount)
	}
	var usedSlots [4]uint64
	if v.stamped && !v.stamps.ValidateEntries() {
		return corrupt("stamp dictionary")
	}
	for row := 0; row < v.rows; row++ {
		if v.stamped {
			if stamp := v.stamps.At(row); stamp.IsZero() || !stamp.Valid() {
				return corrupt("row stamp")
			}
		}
		if len(v.slots) != 0 {
			slot := v.slots[row]
			bit := uint64(1) << uint(slot&63)
			if usedSlots[slot>>6]&bit != 0 {
				return corrupt("posting slot")
			}
			usedSlots[slot>>6] |= bit
		}
		shape := v.RowShape(row)
		if row%compactstream.RestartRows == 0 {
			block := row / compactstream.RestartRows
			for id := range v.shapeCount {
				got := int(binary.LittleEndian.Uint16(v.rankTable[(block*v.shapeCount+id)*2:]))
				if got != shapeRows[id] {
					return corrupt("shape rank checkpoint")
				}
			}
		}
		if v.IsOverflow(row) {
			if shape != v.shapeCount {
				return corrupt("overflow shape code")
			}
			ref, ok := v.OverflowRef(row)
			logicalID, logicalOK := CommonPrimaryLeafLogicalID(v.header.Bucket)
			validRef := ok && logicalOK && ref.Kind == storeframe.PageOverflow &&
				ref.LogicalID >= CommonPrimaryLeafFirstDynamicLogicalID &&
				ref.LogicalID != logicalID && ref.Generation != 0 &&
				ref.Generation <= v.header.Generation &&
				storeframe.ValidPageExtentSize(storeframe.PageOverflow, ref.Length)
			if validateOverflowBounds {
				validRef = validRef && ValidateOverflow(
					ref, logicalID, v.header.Generation, bounds,
				)
			}
			if !validRef {
				return corrupt(fmt.Sprintf(
					"overflow reference row=%d ref=%+v leaf_generation=%d bounds=%+v",
					row, ref, v.header.Generation, bounds,
				))
			}
			continue
		}
		if shape < 0 || shape >= v.shapeCount {
			return corrupt("shape code")
		}
		shapeRows[shape]++
	}
	previous := uint32(0)
	anyUnion := false
	for shape := 0; shape < v.shapeCount; shape++ {
		end := binary.LittleEndian.Uint32(v.shapeDir[shape*4:])
		if end <= previous || uint64(end) > uint64(len(v.shapeData)) {
			return corrupt("shape directory")
		}
		if v.IsUnionShape(shape) {
			anyUnion = true
			raw, ok := v.shapeRawSlice(shape)
			if !ok {
				return corrupt("union shape bounds")
			}
			if err := compactprimary.ValidateUnionShape(raw, shapeRows[shape], v.payload[11], v.dict); err != nil {
				return fmt.Errorf("%w: %v", ErrCommonPrimaryLeafCorrupt, err)
			}
			previous = end
			continue
		}
		entry, ok := v.ShapeEntry(shape)
		if !ok || entry.Rows != shapeRows[shape] {
			return corrupt("shape entry")
		}
		streamRaw := entry.StreamRaw
		var vccRefs [compactstream.VCCMaxRefHoles]compactstream.View
		hasVCC1Flag := v.payload[11]&compactPrimaryHasVCC1 != 0
		for hole := range entry.Template.Holes {
			stream, err := compactstream.OpenWithDict(streamRaw, v.dict)
			if err != nil || !stream.MatchesShapeRows(entry.Rows, v.rows) ||
				(stream.Kind() == compactstream.KindStructural && v.payload[11]&compactPrimaryHasStructural == 0) ||
				(stream.Kind() == compactstream.KindDictFSST && v.payload[11]&compactPrimaryHasTableDict == 0) ||
				((stream.Kind() == compactstream.KindCrossDelta || stream.Kind() == compactstream.KindCrossFD) && !hasVCC1Flag) {
				return corrupt("shape stream")
			}
			if stream.Kind() == compactstream.KindCrossDelta {
				refHole := int(binary.LittleEndian.Uint16(stream.Data()[0:]))
				if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles || !stream.ValidateCrossDeltaRef(hole, &vccRefs[refHole]) {
					return corrupt("cross-delta ref")
				}
			} else if stream.Kind() == compactstream.KindCrossFD {
				refHole := int(binary.LittleEndian.Uint16(stream.Data()[0:]))
				if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles || !stream.ValidateCrossFDRef(hole, &vccRefs[refHole]) {
					return corrupt("cross-fd ref")
				}
			}
			if hasVCC1Flag && hole < compactstream.VCCMaxRefHoles {
				vccRefs[hole] = stream
			}
			streamRaw = streamRaw[stream.Encoded():]
		}
		if len(streamRaw) != 0 {
			return corrupt("shape stream length")
		}
		previous = end
	}
	if anyUnion != v.hasUnion {
		return corrupt("union header flag")
	}
	if int(previous) != len(v.shapeData) {
		return corrupt("shape section length")
	}
	var keyBufs [2][CommonPrimaryLeafMaxKeyBytes]byte
	previousLength := 0
	var keyState compactstream.SeqState
	keyKind := v.key.Kind()
	keyData := v.key.Data()
	frontRestartEnd := 4 * ((v.rows + compactstream.RestartRows - 1) / compactstream.RestartRows)
	for row := 0; row < v.rows; row++ {
		curBuf := keyBufs[row&1][:0]
		prev := keyBufs[(row&1)^1][:previousLength]
		var key []byte
		var ok bool
		if keyKind == compactstream.KindFront {
			if row%compactstream.RestartRows == 0 {
				block := row / compactstream.RestartRows
				wantOff := frontRestartEnd
				if row > 0 {
					wantOff = keyState.Cursor()
				}
				if block*4+4 > len(keyData) || int(binary.LittleEndian.Uint32(keyData[block*4:])) != wantOff {
					return corrupt("key order")
				}
			}
			key, ok = keyState.AppendFrontKey(curBuf, &v.key, row, prev)
		} else if keyKind == compactstream.KindPrefixInt && len(keyData) == 18 && keyData[0]&2 != 0 {
			key, ok = keyState.AppendArithmeticPrefixKey(curBuf, &v.key, row)
		} else {
			key, ok = keyState.AppendValue(curBuf, &v.key, row)
		}
		if !ok || len(key) == 0 || len(key) > CommonPrimaryLeafMaxKeyBytes ||
			row != 0 && bytes.Compare(prev, key) >= 0 {
			return corrupt("key order")
		}
		previousLength = len(key)
	}
	if v.rows > 0 && keyKind == compactstream.KindFront && keyState.Cursor() != len(keyData) {
		return corrupt("key order")
	}
	return nil
}

func (v *CompactPrimaryStripeView) shapeRawSlice(shape int) ([]byte, bool) {
	if v == nil || shape < 0 || shape >= v.shapeCount {
		return nil, false
	}
	start := uint32(0)
	if shape != 0 {
		start = binary.LittleEndian.Uint32(v.shapeDir[(shape-1)*4:])
	}
	end := binary.LittleEndian.Uint32(v.shapeDir[shape*4:])
	if end <= start || uint64(end) > uint64(len(v.shapeData)) {
		return nil, false
	}
	return v.shapeData[start:end], true
}

// ShapeGeometry returns the compactprimary.StripeShapeGeometry view for v.
func (v *CompactPrimaryStripeView) ShapeGeometry() compactprimary.StripeShapeGeometry {
	return compactprimary.StripeShapeGeometry{
		Rows:       v.rows,
		ShapeCount: v.shapeCount,
		ShapeWidth: v.shapeWidth,
		ShapeCodes: v.shapeCodes,
		RankTable:  v.rankTable,
		Overflow:   v.overflow,
	}
}

// IsUnionShape reports whether shape is encoded as a union-template shape.
func (v *CompactPrimaryStripeView) IsUnionShape(shape int) bool {
	if v == nil || !v.hasUnion {
		return false
	}
	raw, ok := v.shapeRawSlice(shape)
	return ok && len(raw) >= compactPrimaryShapeHeader &&
		(raw[6] == compactprimary.ShapeUnion || raw[6] == compactprimary.ShapeUnionDictTpl)
}

// UnionShapeEntry parses union shape metadata at shape.
func (v *CompactPrimaryStripeView) UnionShapeEntry(shape int) (compactprimary.UnionView, bool) {
	raw, ok := v.shapeRawSlice(shape)
	if !ok {
		return compactprimary.UnionView{}, false
	}
	return compactprimary.OpenUnionShape(raw, v.dict, v.hasTableDict)
}

// ShapeEntry parses standard shape metadata at shape.
func (v *CompactPrimaryStripeView) ShapeEntry(shape int) (compactprimary.ShapeView, bool) {
	raw, ok := v.shapeRawSlice(shape)
	if !ok {
		return compactprimary.ShapeView{}, false
	}
	return compactprimary.OpenShapeEntry(raw, v.dict, v.hasTableDict)
}

// RowShape returns the shape ID stored for row, or -1 if out of range.
func (v *CompactPrimaryStripeView) RowShape(row int) int {
	if v == nil {
		return -1
	}
	g := v.ShapeGeometry()
	return g.RowShape(row)
}

// ShapeOrdinal returns row's shape-local ordinal inside shape.
func (v *CompactPrimaryStripeView) ShapeOrdinal(row, shape int) int {
	g := v.ShapeGeometry()
	return g.ShapeOrdinal(row, shape)
}

// Len returns the number of logical rows in v.
func (v *CompactPrimaryStripeView) Len() int {
	if v == nil {
		return 0
	}
	return v.rows
}

// Rows returns the number of logical rows in v, satisfying compactstream.RankLayout.
func (v *CompactPrimaryStripeView) Rows() int { return v.Len() }

// ShapeRows returns the logical row count for shape, satisfying compactstream.RankLayout.
func (v *CompactPrimaryStripeView) ShapeRows(shape int) (int, bool) {
	entry, ok := v.ShapeEntry(shape)
	if !ok {
		return 0, false
	}
	return entry.Rows, true
}

// PrimaryLeafClassPayload classifies an already-opened primary leaf payload.
func PrimaryLeafClassPayload(payload []byte) CommonPrimaryLeafClass {
	if len(payload) < 4 {
		return 0
	}
	if string(payload[:4]) == compactPrimaryMagic {
		return CommonPrimaryLeafCompact
	}
	if string(payload[:4]) == "VCLF" {
		return CommonPrimaryLeafColumnar
	}
	if CommonPrimaryLeafClass(payload[0]) == CommonPrimaryLeafWide {
		return CommonPrimaryLeafWide
	}
	return CommonPrimaryLeafClass(payload[0])
}

// PrimaryLeafClass classifies a full SJPAGE00 primary leaf page by its payload.
func PrimaryLeafClass(page []byte) CommonPrimaryLeafClass {
	if len(page) < storeframe.PageHeaderSize ||
		string(page[0:8]) != "SJPAGE00" ||
		binary.LittleEndian.Uint16(page[10:12]) != storeframe.PageHeaderSize {
		return 0
	}
	payloadLen := int(binary.LittleEndian.Uint32(page[20:24]))
	payloadEnd := storeframe.PageHeaderSize + payloadLen
	if payloadLen < 0 || payloadEnd > len(page) {
		return 0
	}
	return PrimaryLeafClassPayload(page[storeframe.PageHeaderSize:payloadEnd])
}

// ShapeCount returns the number of shapes in v.
func (v *CompactPrimaryStripeView) ShapeCount() int {
	if v == nil {
		return 0
	}
	return v.shapeCount
}

// Header returns v's enclosing leaf header.
func (v *CompactPrimaryStripeView) Header() CommonPrimaryLeafHeader {
	if v == nil {
		return CommonPrimaryLeafHeader{}
	}
	return v.header
}

// SummaryCount is the table-catalog ordered min/max entry count carried by v.
func (v *CompactPrimaryStripeView) SummaryCount() int {
	if v == nil {
		return 0
	}
	return v.summaryCount
}

// Summary returns one borrowed canonical ordered scalar interval.
func (v *CompactPrimaryStripeView) Summary(index int) (minTerm, maxTerm []byte, valid bool) {
	if v == nil || index < 0 || index >= v.summaryCount {
		return nil, nil, false
	}
	return compactprimary.SummaryAt(v.summaryRaw, index)
}

// RowAt returns the key at lexical rank using a stack buffer.
func (v *CompactPrimaryStripeView) RowAt(rank int) ([]byte, bool) {
	var scratch [CommonPrimaryLeafMaxKeyBytes]byte
	return v.AppendKey(scratch[:0], rank)
}

// RankAtSlot maps indexed compact stripes' posting ordinal to lexical rank.
func (v *CompactPrimaryStripeView) RankAtSlot(slot uint8) (int, bool) {
	if v == nil {
		return 0, false
	}
	if len(v.slots) == 0 {
		if int(slot) >= v.rows {
			return 0, false
		}
		return int(slot), true
	}
	if rank := bytes.IndexByte(v.slots, slot); rank >= 0 {
		return rank, true
	}
	return 0, false
}

// ExplicitSlots returns the explicit slot map slice, or nil when implicit.
func (v *CompactPrimaryStripeView) ExplicitSlots() []byte {
	if v == nil {
		return nil
	}
	return v.slots
}

// PostingSlot returns the posting-stable slot ordinal for rank.
func (v *CompactPrimaryStripeView) PostingSlot(rank int) (uint8, bool) {
	if v == nil || rank < 0 || rank >= v.rows || v.rows > CommonPrimaryLeafWideSlots {
		return 0, false
	}
	if len(v.slots) != 0 {
		return v.slots[rank], true
	}
	return uint8(rank), true
}

// IsOverflow reports whether physical row is marked as an overflow row.
func (v *CompactPrimaryStripeView) IsOverflow(row int) bool {
	return v != nil && row >= 0 && row < v.rows && len(v.overflow) != 0 &&
		v.overflow[row>>3]&(byte(1)<<uint(row&7)) != 0
}

// HasOverflowRows reports whether any row refers to an out-of-line value.
func (v *CompactPrimaryStripeView) HasOverflowRows() bool {
	return v != nil && len(v.overflow) != 0
}

// OverflowRef returns the out-of-line PageRef descriptor at row.
func (v *CompactPrimaryStripeView) OverflowRef(row int) (storeframe.PageRef, bool) {
	if !v.IsOverflow(row) {
		return storeframe.PageRef{}, false
	}
	ordinal := 0
	whole := row >> 3
	for _, word := range v.overflow[:whole] {
		ordinal += bits.OnesCount8(word)
	}
	ordinal += bits.OnesCount8(v.overflow[whole] & (byte(1)<<uint(row&7) - 1))
	start := ordinal * storeframe.PageRefSize
	if start < 0 || start+storeframe.PageRefSize > len(v.overflowRef) {
		return storeframe.PageRef{}, false
	}
	return storeframe.DecodePageRef(v.overflowRef[start : start+storeframe.PageRefSize]), true
}

// ChooseInsertSlotHashed selects a temporary posting slot for a delta-overlay insert.
func (v *CompactPrimaryStripeView) ChooseInsertSlotHashed(
	hash uint64,
	additional [4]uint64,
) (uint8, bool) {
	if v == nil || v.rows >= CommonPrimaryLeafWideSlots {
		return 0, false
	}
	start := uint8(hash)
	for step := 0; step < CommonPrimaryLeafWideSlots; step++ {
		slot := start + uint8(step)
		_, baseOccupied := v.RankAtSlot(slot)
		if baseOccupied || additional[slot>>6]&(uint64(1)<<uint(slot&63)) != 0 {
			continue
		}
		return slot, true
	}
	return 0, false
}

// EncodedPayloadBytes returns len(v.Payload()).
func (v *CompactPrimaryStripeView) EncodedPayloadBytes() int {
	if v == nil {
		return 0
	}
	return len(v.payload)
}

// ShapeWidth returns the packed bit width of per-row shape codes (0, 1, 2, ...).
func (v *CompactPrimaryStripeView) ShapeWidth() int {
	if v == nil {
		return 0
	}
	return v.shapeWidth
}

// Stamps returns v's decoded row-stamp view (zero value if unstamped).
func (v *CompactPrimaryStripeView) Stamps() compactprimary.StampView {
	if v == nil {
		return compactprimary.StampView{}
	}
	return v.stamps
}

// FindRestartKey searches v's key stream using its restart checkpoints.
func (v *CompactPrimaryStripeView) FindRestartKey(key []byte) (int, bool) {
	if v == nil {
		return 0, false
	}
	k := v.KeyIndex()
	return k.FindRestartKey(key)
}

// LoadBlockOrdinals fills next[:v.ShapeCount()] from v's restart rank table
// plus cached intra-block shapeSeen counts when *shapeBlock matches row's block.
func (v *CompactPrimaryStripeView) LoadBlockOrdinals(
	row int,
	shapeBlock *int,
	shapeSeen []uint8,
	next []int,
) bool {
	if v == nil || shapeBlock == nil || row < 0 || row >= v.rows ||
		len(shapeSeen) < v.shapeCount || len(next) < v.shapeCount {
		return false
	}
	block := row / compactstream.RestartRows
	if *shapeBlock != block {
		return false
	}
	off := block * v.shapeCount * 2
	if off < 0 || off+v.shapeCount*2 > len(v.rankTable) {
		return false
	}
	for s := range v.shapeCount {
		next[s] = int(binary.LittleEndian.Uint16(v.rankTable[off+s*2:])) + int(shapeSeen[s])
	}
	return true
}

// SaveBlockOrdinals updates (*shapeBlock, shapeSeen) for row from next[:v.ShapeCount()].
// It sets *shapeBlock to -1 when the cache cannot represent row cleanly.
func (v *CompactPrimaryStripeView) SaveBlockOrdinals(
	row int,
	shapeBlock *int,
	shapeSeen []uint8,
	next []int,
) {
	if v == nil || shapeBlock == nil {
		return
	}
	if v.shapeCount <= 1 || row < 0 || row >= v.rows ||
		len(shapeSeen) < v.shapeCount || len(next) < v.shapeCount {
		*shapeBlock = -1
		return
	}
	block := row / compactstream.RestartRows
	if row%compactstream.RestartRows == 0 {
		clear(shapeSeen[:v.shapeCount])
		*shapeBlock = block
		return
	}
	off := block * v.shapeCount * 2
	if off < 0 || off+v.shapeCount*2 > len(v.rankTable) {
		*shapeBlock = -1
		return
	}
	for s := range v.shapeCount {
		base := int(binary.LittleEndian.Uint16(v.rankTable[off+s*2:]))
		diff := next[s] - base
		if diff < 0 || diff > compactstream.RestartRows {
			*shapeBlock = -1
			return
		}
		shapeSeen[s] = uint8(diff)
	}
	*shapeBlock = block
}

// InitDrainOrdinals fills next[:v.ShapeCount()] with shape ordinals at row by
// loading row's restart checkpoint and scanning any preceding rows in the block.
func (v *CompactPrimaryStripeView) InitDrainOrdinals(row int, next []int) bool {
	if v == nil || row < 0 || row >= v.rows || len(next) < v.shapeCount {
		return false
	}
	block := row / compactstream.RestartRows
	off := block * v.shapeCount * 2
	if off < 0 || off+v.shapeCount*2 > len(v.rankTable) {
		return false
	}
	for s := range v.shapeCount {
		next[s] = int(binary.LittleEndian.Uint16(v.rankTable[off+s*2:]))
	}
	for at := block * compactstream.RestartRows; at < row; at++ {
		shape := v.RowShape(at)
		if shape < 0 || shape >= v.shapeCount {
			return false
		}
		next[shape]++
	}
	return true
}
