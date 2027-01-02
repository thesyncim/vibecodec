package columnbatch

import (
	"encoding/binary"
	"math"
	"slices"
)

// ColumnReplacement specifies a single column to replace in SpliceStripeColumnsInto.
type ColumnReplacement struct {
	ColIdx int
	Col    *Column
}

// SpliceStripeColumnsInto builds a valid VCSD stripe by re-encoding only the
// columns listed in replacements and raw-copying every untouched column span
// verbatim (preserving original encodings and column CRCs) while recomputing
// directory offsets and the outer directory CRC.
// Keep dst disjoint from src and replacement column buffers.
func SpliceStripeColumnsInto(dst []byte, src []byte, replacements []ColumnReplacement) ([]byte, error) {
	enc := stripeEncoderPool.Get()
	out, err := enc.SpliceStripeColumnsInto(dst, src, replacements)
	stripeEncoderPool.Put(enc)
	return out, err
}

// SpliceStripeColumnsInto builds a valid VCSD stripe using e's reusable scratch
// buffers. Warm reuse with dst[:0] achieves 0 allocs/op when dst has capacity.
// Rejects corrupt src, out-of-range or duplicate column indices, nil columns,
// row-count mismatches, type/scale mismatches, and non-empty name mismatches
// fail-closed.
func (e *StripeEncoder) SpliceStripeColumnsInto(dst []byte, src []byte, replacements []ColumnReplacement) ([]byte, error) {
	d, err := openDirectory(src, len(src), true, true, true)
	if err != nil {
		return nil, err
	}
	if len(replacements) > d.cols {
		return nil, ErrBoundsExceeded
	}

	// Build reusable colIdx -> replacements index table (-1 = untouched).
	if cap(e.spliceMap) < d.cols {
		e.spliceMap = make([]int, d.cols)
	} else {
		e.spliceMap = e.spliceMap[:d.cols]
	}
	smap := e.spliceMap
	for i := range smap {
		smap[i] = -1
	}

	for ri, rep := range replacements {
		if rep.ColIdx < 0 || rep.ColIdx >= d.cols {
			return nil, ErrBoundsExceeded
		}
		if smap[rep.ColIdx] >= 0 {
			return nil, ErrInvalidColumn
		}
		col := rep.Col
		if col == nil || col.Rows != d.rows || !col.validShape(d.rows) {
			return nil, ErrInvalidColumn
		}
		sp := stripeSpan(src, rep.ColIdx)
		if col.Type != sp.colType || col.Scale != sp.scale {
			return nil, ErrInvalidColumn
		}
		if col.Name != "" && col.Name != string(src[sp.nameStart:sp.nameEnd]) {
			return nil, ErrInvalidColumn
		}
		smap[rep.ColIdx] = ri
	}

	start := len(dst)
	dirSize := directorySize(d.cols)
	dst = slices.Grow(dst, dirSize)[:start+dirSize]
	copy(dst[start:start+12], src[0:12])

	for i := 0; i < d.cols; i++ {
		sp := stripeSpan(src, i)
		if ri := smap[i]; ri >= 0 {
			col := replacements[ri].Col
			name := col.Name
			if name == "" {
				name = string(src[sp.nameStart:sp.nameEnd])
			}
			dst, err = e.encodeColumnWithName(dst, col, name, d.rows, start, i)
			if err != nil {
				return nil, err
			}
			continue
		}
		dst = append(dst, src[sp.nameStart:sp.payloadEnd]...)
		if uint64(len(dst)-start) > math.MaxUint32 {
			return nil, ErrBoundsExceeded
		}
		dirPos := directorySize(i)
		entryDst := dst[start+dirPos : start+dirPos+StripeEntrySize]
		copy(entryDst, src[dirPos:dirPos+StripeEntrySize])
		binary.LittleEndian.PutUint32(entryDst[0:4], uint32(len(dst)-start))
	}

	crc := directoryCRC(dst[start : start+dirSize])
	binary.LittleEndian.PutUint32(dst[start+12:start+16], crc)
	return dst, nil
}
