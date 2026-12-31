package columnarleaf

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/thesyncim/vibecodec/columnbatch"
)

// Header returns the leaf's CommonPrimaryLeafHeader.
func (v ColumnarPrimaryLeafView) Header() CommonPrimaryLeafHeader { return v.header }

// Len returns the number of rows in the leaf.
func (v ColumnarPrimaryLeafView) Len() int { return v.rows }

// NumCols returns the number of columns in the leaf.
func (v ColumnarPrimaryLeafView) NumCols() int { return v.cols }

// IsWide reports whether this leaf carries wide WSK1 skip metadata.
func (v ColumnarPrimaryLeafView) IsWide() bool { return v.flags&columnarFlagWideSkip != 0 }

// HasStripeOverflow reports whether the VCSB stripe lives in PageOverflow extents.
func (v ColumnarPrimaryLeafView) HasStripeOverflow() bool {
	return v.flags&columnarFlagStripeOverflow != 0
}

// HasKeysOverflow reports whether the keyBlock lives in PageOverflow extents.
func (v ColumnarPrimaryLeafView) HasKeysOverflow() bool {
	return v.flags&columnarFlagKeysOverflow != 0
}

// StripeOverflowHead returns the head PageRef of the stripe overflow chain.
func (v ColumnarPrimaryLeafView) StripeOverflowHead() PageRef { return v.stripeOverflowHead }

// StripeTotalBytes returns the total length of the VCSB stripe payload.
func (v ColumnarPrimaryLeafView) StripeTotalBytes() uint32 {
	if v.HasStripeOverflow() {
		return v.stripeTotal
	}
	return uint32(len(v.stripeData))
}

// KeyOverflowHead returns the head PageRef of the keyBlock overflow chain.
func (v ColumnarPrimaryLeafView) KeyOverflowHead() PageRef { return v.keyOverflowHead }

// KeyBlockTotalBytes returns the total length of the encoded keyBlock payload.
func (v ColumnarPrimaryLeafView) KeyBlockTotalBytes() uint32 {
	if v.HasKeysOverflow() {
		return v.keyBlockTotal
	}
	return uint32(len(v.keyBlock))
}

// ExtLastKey returns the inline max key when HasKeysOverflow is true.
func (v ColumnarPrimaryLeafView) ExtLastKey() ([]byte, bool) {
	if v.HasKeysOverflow() && len(v.extLastKey) > 0 {
		return v.extLastKey, true
	}
	return nil, false
}

// InlineStripe returns the raw inline VCSB stripe bytes (nil when overflowed).
func (v ColumnarPrimaryLeafView) InlineStripe() []byte { return v.stripeData }

// FirstKey returns a zero-copy slice of the leaf's first key, or (nil, false) if empty.
func (v ColumnarPrimaryLeafView) FirstKey() ([]byte, bool) {
	if v.HasKeysOverflow() {
		if len(v.extFirstKey) == 0 {
			return nil, false
		}
		return v.extFirstKey, true
	}
	if _, ok := v.OrdinalBase(); ok {
		return v.keyBlock[:8:8], true
	}
	return columnbatch.FirstKeyInBlock(v.keyBlock, v.rows)
}

// OrdinalBase returns the first physical key for a dense run of big-endian uint64 keys.
func (v *ColumnarPrimaryLeafView) OrdinalBase() (uint64, bool) {
	if v.flags&columnbatch.LeafFlagOrdinalKeys == 0 {
		return 0, false
	}
	return binary.BigEndian.Uint64(v.keyBlock), true
}

// FindKey resolves an ordinal arithmetically or seeks a restart anchor.
func (v *ColumnarPrimaryLeafView) FindKey(key []byte) (int, bool) {
	if base, ok := v.OrdinalBase(); ok {
		if len(key) != 8 {
			return 0, false
		}
		idx := binary.BigEndian.Uint64(key) - base
		if idx >= uint64(v.rows) {
			return 0, false
		}
		return int(idx), true
	}
	rank, found, ok := columnbatch.SeekKeyBlock(v.keyBlock, v.rows, key)
	if !ok || !found {
		return 0, false
	}
	return rank, true
}

// AppendKey appends the physical key at row to dst.
func (v *ColumnarPrimaryLeafView) AppendKey(dst []byte, row int) ([]byte, bool) {
	if row < 0 || row >= v.rows {
		return dst, false
	}
	if v.HasKeysOverflow() {
		if row == 0 {
			return append(dst, v.extFirstKey...), true
		}
		if row == v.rows-1 {
			return append(dst, v.extLastKey...), true
		}
		return dst, false
	}
	if base, ok := v.OrdinalBase(); ok {
		return binary.BigEndian.AppendUint64(dst, base+uint64(row)), true
	}
	return columnbatch.AppendKeyFromBlock(dst, v.keyBlock, v.rows, row)
}

// DecodeKeysInto materializes keys only for callers requesting a key vector.
func (v *ColumnarPrimaryLeafView) DecodeKeysInto(dst [][]byte, arena []byte) ([][]byte, []byte, bool) {
	base, ok := v.OrdinalBase()
	if !ok {
		return columnbatch.DecodeKeyBlockInto(v.keyBlock, v.rows, dst, arena)
	}
	dst = slices.Grow(dst[:0], v.rows)[:v.rows]
	arena = slices.Grow(arena[:0], 8*v.rows)[:8*v.rows]
	for i := range dst {
		key := arena[i*8 : i*8+8 : i*8+8]
		binary.BigEndian.PutUint64(key, base+uint64(i))
		dst[i] = key
	}
	return dst, arena, true
}

// DecodeProjectedInto decodes ONLY the requested column indices (cols == nil
// for all columns; non-nil empty []int{} for row-count-only) directly into dst.
// When dst is warm, this performs 0 allocations/op for schemas with <= 64 cols.
func (v *ColumnarPrimaryLeafView) DecodeProjectedInto(dst *columnbatch.Batch, cols []int) error {
	if v.trustedCRC {
		return columnbatch.DecodeBatchProjectedTrustedCRCInto(dst, v.stripeData, cols)
	}
	return columnbatch.DecodeBatchProjectedInto(dst, v.stripeData, cols)
}

// DecodeRowProjectedInto decodes ONLY the single row at rowIdx for the
// requested column indices (cols == nil for all columns; non-nil empty []int{}
// for 0 columns with dst.Rows == 1) directly into dst without decoding the
// remaining rows in the leaf.
func (v *ColumnarPrimaryLeafView) DecodeRowProjectedInto(dst *columnbatch.Batch, rowIdx int, cols []int) error {
	if v.trustedCRC {
		return columnbatch.DecodeRowProjectedTrustedCRCInto(dst, v.stripeData, rowIdx, cols)
	}
	return columnbatch.DecodeRowProjectedInto(dst, v.stripeData, rowIdx, cols)
}

// DecodeInto decodes all columns of the leaf directly into dst.
func (v *ColumnarPrimaryLeafView) DecodeInto(dst *columnbatch.Batch) error {
	return v.DecodeProjectedInto(dst, nil)
}

// MatchesSchema reports whether the leaf's embedded stripe has the exact same
// column count, column types, and decimal scales as batch without decoding any
// column payloads (0 allocs/op).
func (v *ColumnarPrimaryLeafView) MatchesSchema(batch *columnbatch.Batch) bool {
	return columnbatch.MatchesStripeSchema(v.stripeData, batch)
}

// RestampColumnarPrimaryLeafPage copies a validated "VCSB" primary leaf page
// into dst, updates its generation and bucket LogicalID, and reseals its
// CRC32C trailer without decoding or re-encoding the columnar payload.
func RestampColumnarPrimaryLeafPage(
	dst, src []byte,
	generation uint64,
	bucket BucketID,
) error {
	if generation == 0 || generation >= uint64(1)<<48 ||
		len(src) < PageHeaderSize+PageTrailerSize || len(dst) < len(src) {
		return fmt.Errorf("%w: restamp columnar leaf args", ErrInvalidWrite)
	}
	if !IsColumnarPrimaryLeafPage(src) {
		return ErrCommonPrimaryLeafCorrupt
	}
	logicalID, ok := CommonPrimaryLeafLogicalID(bucket)
	if !ok {
		return ErrCommonPrimaryLeafCorrupt
	}
	page := dst[:len(src)]
	copy(page, src)
	binary.LittleEndian.PutUint64(page[24:32], generation)
	binary.LittleEndian.PutUint64(page[32:40], logicalID)
	if _, err := SealPage(page); err != nil {
		return err
	}
	return nil
}
