package columnarleaf

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/thesyncim/vibecodec/columnbatch"
)

const (
	columnarFlagWideSkip       = columnbatch.LeafFlagWideSkip
	columnarFlagStripeOverflow = columnbatch.LeafFlagStripeOverflow
	columnarFlagKeysOverflow   = columnbatch.LeafFlagKeysOverflow

	// ColumnarWideLeafMaxRows is the maximum number of rows stored in one wide
	// cold "VCLF" block (matching columnbatch.MaxWideStripeRows).
	ColumnarWideLeafMaxRows = columnbatch.MaxWideStripeRows

	// ColumnarWideMaxStripeBytes bounds the uncompressed VCSD wide stripe payload
	// stored inline or in chained <= 64 KiB PageOverflow extents.
	ColumnarWideMaxStripeBytes = columnbatch.MaxWideStripeBytes

	ColumnarWideSkipMagic                    = columnbatch.WideSkipMagic
	ColumnarWideSkipVersion                  = columnbatch.WideSkipVersion
	ColumnarWideSkipMaxBoundBytes            = columnbatch.WideSkipMaxBoundBytes
	ColumnarWideSkipMaxInlineVTT1BytesPerCol = columnbatch.WideSkipMaxInlineVTT1BytesPerCol
	ColumnarWideSkipMaxTotalBytes            = columnbatch.WideSkipMaxTotalBytes

	columnarWideOverflowRefBytes = PageRefSize + 4
)

// ColumnarWideLeafBuilder owns scratch for one writer. Neither the sealed
// page nor the skip trailer borrows the builder after the call returns.
type ColumnarWideLeafBuilder struct {
	payload []byte
	skip    columnbatch.WideSkipBuilder
}

// Reset clears the builder for reuse after all in-flight calls finish.
func (b *ColumnarWideLeafBuilder) Reset() {
	if b != nil {
		b.payload = b.payload[:0]
		b.skip.Reset()
	}
}

// EncodeColumnarKeyBlockInto encodes strictly sorted primary keys into the
// canonical restart-anchor front-coded keyBlock format.
func EncodeColumnarKeyBlockInto(dst []byte, keys [][]byte) ([]byte, error) {
	if err := validateStrictSortedKeys(keys, ColumnarWideLeafMaxRows); err != nil {
		return dst, err
	}
	return columnbatch.EncodeKeyBlock(dst, keys), nil
}

func initColumnarWidePayload(
	builder *ColumnarWideLeafBuilder,
	flags uint16,
	colCount, rowCount int,
	keySecLen, stripeSecLen, skipLen int,
) ([]byte, bool) {
	totalPayload := uint64(columnarPrimaryHeaderBytes) + uint64(keySecLen) + uint64(stripeSecLen) + uint64(skipLen)
	if totalPayload > uint64(CommonPrimaryLeafMaxExtentBytes-PageHeaderSize-PageTrailerSize) {
		return nil, false
	}
	n := int(totalPayload)
	var p []byte
	if builder != nil {
		if cap(builder.payload) < n {
			builder.payload = make([]byte, n)
		}
		p = builder.payload[:n]
	} else {
		p = make([]byte, n)
	}
	copy(p[0:4], columnarPrimaryMagic)
	binary.LittleEndian.PutUint16(p[4:6], flags)
	binary.LittleEndian.PutUint16(p[6:8], uint16(colCount))
	binary.LittleEndian.PutUint32(p[8:12], uint32(rowCount))
	binary.LittleEndian.PutUint32(p[12:16], uint32(keySecLen))
	binary.LittleEndian.PutUint32(p[16:20], uint32(stripeSecLen))
	binary.LittleEndian.PutUint32(p[20:24], uint32(skipLen))
	return p, true
}

// WideKeys describes the inline key section. Ordinal stores a single big-endian
// base. Otherwise Data holds a restart block, or is empty for external keys.
type WideKeys struct {
	Data    []byte
	Ordinal bool
}

func (k WideKeys) flags(rows int) (uint16, error) {
	if !k.Ordinal {
		return columnarFlagWideSkip, nil
	}
	if rows <= 0 || len(k.Data) != 8 || binary.BigEndian.Uint64(k.Data) > ^uint64(0)-uint64(rows-1) {
		return 0, ErrInvalidWrite
	}
	return columnarFlagWideSkip | columnbatch.LeafFlagOrdinalKeys, nil
}

// BuildColumnarWideLeafInline seals a wide "VCLF" leaf 100% inline (zero
// overflow pages) if header + keyBlock + stripeData + skipMeta fits in
// CommonPrimaryLeafMaxExtentBytes (64 KiB). Returns (nil, false, nil) if it
// exceeds 64 KiB so the caller can spill via BuildColumnarWideLeafExternal.
func BuildColumnarWideLeafInline(
	dst []byte,
	header CommonPrimaryLeafHeader,
	keys WideKeys,
	stripeData []byte,
	skipMeta []byte,
	rowCount, colCount int,
	builder *ColumnarWideLeafBuilder,
) ([]byte, bool, error) {
	if rowCount < 0 || rowCount > ColumnarWideLeafMaxRows || colCount <= 0 || colCount > columnbatch.MaxBatchCols {
		return nil, false, ErrInvalidWrite
	}
	if len(stripeData) > ColumnarWideMaxStripeBytes {
		return nil, false, ErrInvalidWrite
	}
	flags, err := keys.flags(rowCount)
	if err != nil {
		return nil, false, err
	}
	keyBlock := keys.Data
	p, ok := initColumnarWidePayload(builder, flags, colCount, rowCount, len(keyBlock), len(stripeData), len(skipMeta))
	if !ok {
		return nil, false, nil
	}
	off := columnarPrimaryHeaderBytes
	copy(p[off:], keyBlock)
	off += len(keyBlock)
	copy(p[off:], stripeData)
	off += len(stripeData)
	copy(p[off:], skipMeta)
	page, err := sealColumnarPayload(dst, header, p)
	if err != nil {
		return nil, false, err
	}
	return page, true, nil
}

// BuildColumnarWideLeafExternal seals a <= 64 KiB wide "VCLF" PagePrimaryLeaf
// whose stripe payload (and optionally keyBlock) resides in chained <= 64 KiB
// PageOverflow extents inside the same durable table file.
func BuildColumnarWideLeafExternal(
	dst []byte,
	header CommonPrimaryLeafHeader,
	rowCount, colCount int,
	keys WideKeys,
	keysOverflow bool,
	firstKey, lastKey []byte,
	keyOverflowHead PageRef,
	keyBlockTotal uint32,
	inlineStripe []byte,
	stripeOverflow bool,
	stripeOverflowHead PageRef,
	stripeTotal uint32,
	skipMeta []byte,
	builder *ColumnarWideLeafBuilder,
) ([]byte, error) {
	if rowCount < 0 || rowCount > ColumnarWideLeafMaxRows || colCount <= 0 || colCount > columnbatch.MaxBatchCols {
		return nil, ErrInvalidWrite
	}
	flags, err := keys.flags(rowCount)
	if err != nil || keysOverflow && keys.Ordinal {
		return nil, ErrInvalidWrite
	}
	inlineKeyBlock := keys.Data
	var keySectionLen int
	if keysOverflow {
		if keyOverflowHead == (PageRef{}) || keyOverflowHead.Kind != PageOverflow ||
			len(firstKey) == 0 || len(firstKey) > CommonPrimaryLeafMaxKeyBytes ||
			len(lastKey) == 0 || len(lastKey) > CommonPrimaryLeafMaxKeyBytes ||
			bytes.Compare(firstKey, lastKey) > 0 || keyBlockTotal == 0 {
			return nil, ErrInvalidWrite
		}
		flags |= columnarFlagKeysOverflow
		keySectionLen = columnarWideOverflowRefBytes + 2 + len(firstKey) + 2 + len(lastKey)
	} else {
		keySectionLen = len(inlineKeyBlock)
	}
	var stripeSectionLen int
	if stripeOverflow {
		if stripeOverflowHead == (PageRef{}) || stripeOverflowHead.Kind != PageOverflow ||
			stripeTotal == 0 || stripeTotal > ColumnarWideMaxStripeBytes {
			return nil, ErrInvalidWrite
		}
		flags |= columnarFlagStripeOverflow
		stripeSectionLen = columnarWideOverflowRefBytes
	} else {
		if len(inlineStripe) > ColumnarWideMaxStripeBytes {
			return nil, ErrInvalidWrite
		}
		stripeSectionLen = len(inlineStripe)
	}

	p, ok := initColumnarWidePayload(builder, flags, colCount, rowCount, keySectionLen, stripeSectionLen, len(skipMeta))
	if !ok {
		return nil, ErrCommonPrimaryLeafFull
	}
	off := columnarPrimaryHeaderBytes
	if keysOverflow {
		encodePageRef(p[off:off+PageRefSize], keyOverflowHead)
		off += PageRefSize
		binary.LittleEndian.PutUint32(p[off:off+4], keyBlockTotal)
		off += 4
		binary.LittleEndian.PutUint16(p[off:off+2], uint16(len(firstKey)))
		off += 2
		copy(p[off:], firstKey)
		off += len(firstKey)
		binary.LittleEndian.PutUint16(p[off:off+2], uint16(len(lastKey)))
		off += 2
		copy(p[off:], lastKey)
		off += len(lastKey)
	} else {
		copy(p[off:], inlineKeyBlock)
		off += len(inlineKeyBlock)
	}
	if stripeOverflow {
		encodePageRef(p[off:off+PageRefSize], stripeOverflowHead)
		off += PageRefSize
		binary.LittleEndian.PutUint32(p[off:off+4], stripeTotal)
		off += 4
	} else {
		copy(p[off:], inlineStripe)
		off += len(inlineStripe)
	}
	copy(p[off:], skipMeta)
	return sealColumnarPayload(dst, header, p)
}

func openColumnarWideLeafPayload(
	payload []byte,
	pageHeader PageHeader,
	bucket BucketID,
	fullValidate bool,
) (ColumnarPrimaryLeafView, error) {
	corrupt := func(what string) (ColumnarPrimaryLeafView, error) {
		return ColumnarPrimaryLeafView{}, fmt.Errorf("%w: wide columnar leaf %s", ErrCommonPrimaryLeafCorrupt, what)
	}
	flags := binary.LittleEndian.Uint16(payload[4:6])
	if flags == 0 || !columnbatch.ValidLeafFlags(flags) {
		return corrupt("flags")
	}
	colCount := int(binary.LittleEndian.Uint16(payload[6:8]))
	rowCountU32 := binary.LittleEndian.Uint32(payload[8:12])
	keySecLenU32 := binary.LittleEndian.Uint32(payload[12:16])
	stripeSecLenU32 := binary.LittleEndian.Uint32(payload[16:20])
	skipLenU32 := binary.LittleEndian.Uint32(payload[20:24])
	if colCount <= 0 || colCount > columnbatch.MaxBatchCols || rowCountU32 > ColumnarWideLeafMaxRows {
		return corrupt("counts")
	}
	if uint64(columnarPrimaryHeaderBytes)+uint64(keySecLenU32)+uint64(stripeSecLenU32)+uint64(skipLenU32) != uint64(len(payload)) {
		return corrupt("section bounds")
	}
	rows := int(rowCountU32)
	off := columnarPrimaryHeaderBytes
	keySec := payload[off : off+int(keySecLenU32)]
	off += int(keySecLenU32)
	stripeSec := payload[off : off+int(stripeSecLenU32)]
	off += int(stripeSecLenU32)
	skipSec := payload[off : off+int(skipLenU32)]

	view := ColumnarPrimaryLeafView{
		header: CommonPrimaryLeafHeader{
			StoreID:    pageHeader.StoreID,
			Generation: pageHeader.Generation,
			Bucket:     bucket,
			PageSize:   pageHeader.PageSize,
		},
		flags:       flags,
		rows:        rows,
		cols:        colCount,
		skipSection: skipSec,
	}

	if flags&columnarFlagKeysOverflow != 0 {
		if len(keySec) < columnarWideOverflowRefBytes+4 {
			return corrupt("key overflow header truncated")
		}
		if !pageRefReservedZero(keySec[:PageRefSize]) {
			return corrupt("key overflow ref reserved bytes")
		}
		kRef := decodePageRef(keySec[:PageRefSize])
		kTotal := binary.LittleEndian.Uint32(keySec[PageRefSize : PageRefSize+4])
		if kRef == (PageRef{}) || kRef.Kind != PageOverflow || kTotal == 0 {
			return corrupt("key overflow ref invalid")
		}
		kpos := columnarWideOverflowRefBytes
		fkLen := int(binary.LittleEndian.Uint16(keySec[kpos : kpos+2]))
		kpos += 2
		if fkLen == 0 || fkLen > CommonPrimaryLeafMaxKeyBytes || kpos+fkLen+2 > len(keySec) {
			return corrupt("key overflow firstKey bounds")
		}
		fk := keySec[kpos : kpos+fkLen]
		kpos += fkLen
		lkLen := int(binary.LittleEndian.Uint16(keySec[kpos : kpos+2]))
		kpos += 2
		if lkLen == 0 || lkLen > CommonPrimaryLeafMaxKeyBytes || kpos+lkLen != len(keySec) {
			return corrupt("key overflow lastKey bounds")
		}
		lk := keySec[kpos : kpos+lkLen]
		if bytes.Compare(fk, lk) > 0 {
			return corrupt("key overflow firstKey > lastKey")
		}
		view.keyOverflowHead = kRef
		view.keyBlockTotal = kTotal
		view.extFirstKey = fk
		view.extLastKey = lk
	} else {
		view.keyBlock = keySec
		if flags&columnbatch.LeafFlagOrdinalKeys != 0 {
			if _, err := (WideKeys{Data: keySec, Ordinal: true}).flags(rows); err != nil {
				return corrupt("ordinal key run")
			}
		} else if msg := validateInlineKeyBlockHeader(keySec, rows, fullValidate); msg != "" {
			return corrupt(msg)
		}
	}

	if flags&columnarFlagStripeOverflow != 0 {
		if len(stripeSec) != columnarWideOverflowRefBytes {
			return corrupt("stripe overflow header length")
		}
		if !pageRefReservedZero(stripeSec[:PageRefSize]) {
			return corrupt("stripe overflow ref reserved bytes")
		}
		sRef := decodePageRef(stripeSec[:PageRefSize])
		sTotal := binary.LittleEndian.Uint32(stripeSec[PageRefSize : PageRefSize+4])
		if sRef == (PageRef{}) || sRef.Kind != PageOverflow || sTotal == 0 || sTotal > ColumnarWideMaxStripeBytes {
			return corrupt("stripe overflow ref invalid")
		}
		view.stripeOverflowHead = sRef
		view.stripeTotal = sTotal
	} else {
		view.stripeData = stripeSec
		if fullValidate {
			sCols, sRows, err := columnbatch.ValidateWideStripe(stripeSec)
			if err != nil {
				return ColumnarPrimaryLeafView{}, fmt.Errorf("%w: wide stripe: %w", ErrCommonPrimaryLeafCorrupt, err)
			}
			if sCols != colCount || sRows != rows {
				return corrupt("stripe header count mismatch")
			}
		}
	}

	if fullValidate {
		if _, err := OpenWideBlockSkipView(skipSec, colCount); err != nil {
			return ColumnarPrimaryLeafView{}, err
		}
	} else if len(skipSec) < columnbatch.WideSkipHeaderBytes || string(skipSec[0:4]) != ColumnarWideSkipMagic {
		return corrupt("skip magic")
	}
	return view, nil
}

// ColumnarWideLeafView is a zero-copy immutable view over a validated wide
// "VCLF" leaf (either inline or backed by chained <= 64 KiB PageOverflow extents).
type ColumnarWideLeafView struct {
	ColumnarPrimaryLeafView
	skip columnbatch.WideSkipView
}

// OpenColumnarWideLeafView validates and opens a wide (or standard) "VCLF"
// primary leaf from raw page bytes with zero heap allocations.
func OpenColumnarWideLeafView(
	src []byte,
	storeID [16]byte,
	bucket BucketID,
	expected PageRef,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) (ColumnarWideLeafView, error) {
	v, err := OpenColumnarPrimaryLeaf(src, storeID, bucket, expected, selectingGeneration, bounds)
	if err != nil {
		return ColumnarWideLeafView{}, err
	}
	return wideViewFromLeaf(v)
}

// AdmittedCachedColumnarWideLeaf opens an already PageCache-admitted wide
// (or standard) "VCLF" leaf with zero heap allocations.
func AdmittedCachedColumnarWideLeaf(
	pageHeader PageHeader,
	payload []byte,
	storeID [16]byte,
	bucket BucketID,
) (ColumnarWideLeafView, bool) {
	v, ok := AdmittedCachedColumnarPrimaryLeaf(pageHeader, payload, storeID, bucket)
	if !ok {
		return ColumnarWideLeafView{}, false
	}
	wv, err := wideViewFromLeaf(v)
	if err != nil {
		return ColumnarWideLeafView{}, false
	}
	return wv, true
}

func wideViewFromLeaf(v ColumnarPrimaryLeafView) (ColumnarWideLeafView, error) {
	wv := ColumnarWideLeafView{ColumnarPrimaryLeafView: v}
	if v.flags&columnarFlagWideSkip != 0 {
		var ok bool
		wv.skip, ok = columnbatch.AdmittedWideSkipView(v.skipSection, v.cols)
		if !ok {
			return ColumnarWideLeafView{}, ErrCommonPrimaryLeafCorrupt
		}
	}
	return wv, nil
}

// Leaf returns the underlying ColumnarPrimaryLeafView.
func (w ColumnarWideLeafView) Leaf() ColumnarPrimaryLeafView { return w.ColumnarPrimaryLeafView }

// Rows returns the number of rows in the block.
func (w ColumnarWideLeafView) Rows() int { return w.rows }

// Cols returns the number of columns in the block.
func (w ColumnarWideLeafView) Cols() int { return w.cols }

// SkipMeta returns a borrowed, immutable skip view (Valid() == false for standard leaves).
func (w ColumnarWideLeafView) SkipMeta() columnbatch.WideSkipView { return w.skip }

// LastKey returns the block's maximum primary key (appended to dst when inline).
func (w ColumnarWideLeafView) LastKey(dst []byte) ([]byte, bool) {
	if w.HasKeysOverflow() {
		return append(dst, w.extLastKey...), len(w.extLastKey) > 0
	}
	if w.rows == 0 {
		return dst, false
	}
	return w.AppendKey(dst, w.rows-1)
}
