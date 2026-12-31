package columnarleaf

import "github.com/thesyncim/vibecodec/columnbatch"

// BuildColumnarWideSkipMetaInto appends the WSK1 trailer to caller-owned dst.
// The builder is exclusively borrowed for the call. Supply a reusable builder
// for text filters to retain the bounded VTT1 construction scratch.
func BuildColumnarWideSkipMetaInto(
	dst []byte,
	wb *columnbatch.WideBatch,
	skipTextCols []int,
	builder *ColumnarWideLeafBuilder,
) ([]byte, error) {
	var skip *columnbatch.WideSkipBuilder
	if builder != nil {
		skip = &builder.skip
	}
	out, err := skip.BuildMetaInto(dst, wb, skipTextCols)
	if err != nil {
		return dst, ErrInvalidWrite
	}
	return out, nil
}

// StripColumnarWideSkipVTT1Into appends the bounds-only trailer to dst.
// A corrupt source is a leaf error. Neither slice is retained after return.
func StripColumnarWideSkipVTT1Into(dst, src []byte, expectCols int) ([]byte, error) {
	out, err := columnbatch.StripWideSkipVTT1Into(dst, src, expectCols)
	if err != nil {
		return dst, ErrCommonPrimaryLeafCorrupt
	}
	return out, nil
}

// OpenWideBlockSkipView checks all WSK1 and embedded VTT1 bounds and checksums.
// The returned view borrows src. Keep it immutable until the last reader exits.
func OpenWideBlockSkipView(src []byte, expectCols int) (columnbatch.WideSkipView, error) {
	view, err := columnbatch.OpenWideSkipView(src, expectCols)
	if err != nil {
		return columnbatch.WideSkipView{}, ErrCommonPrimaryLeafCorrupt
	}
	return view, nil
}
