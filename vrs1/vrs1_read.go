package vrs1

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/structural"
)

// Open validates the VRS1 header, CRC-32C, schema match, and contiguous column
// directory bounds with zero heap allocations.
func Open(src []byte, schema *Schema) (Stripe, error) {
	if schema == nil {
		return Stripe{}, ErrSchema
	}
	if len(src) < stripeHeaderBytes+stripeCRCBytes {
		return Stripe{}, fmt.Errorf("%w: truncated header", ErrCorrupt)
	}
	if src[0] != stripeMagic[0] || src[1] != stripeMagic[1] ||
		src[2] != stripeMagic[2] || src[3] != stripeMagic[3] {
		return Stripe{}, fmt.Errorf("%w: bad magic", ErrCorrupt)
	}
	if src[4] != stripeVersion {
		return Stripe{}, fmt.Errorf("%w: unsupported version %d", ErrCorrupt, src[4])
	}
	if src[5] != 0 {
		return Stripe{}, fmt.Errorf("%w: non-zero flags %#x", ErrCorrupt, src[5])
	}
	colCount := int(binary.LittleEndian.Uint16(src[6:8]))
	if colCount != len(schema.cols) {
		return Stripe{}, fmt.Errorf("%w: column count %d != %d", ErrCorrupt, colCount, len(schema.cols))
	}
	rowCount := binary.LittleEndian.Uint32(src[8:12])
	if rowCount > MaxStripeRows {
		return Stripe{}, fmt.Errorf("%w: row count %d exceeds cap", ErrCorrupt, rowCount)
	}
	bodyEnd := len(src) - stripeCRCBytes
	wantCRC := binary.LittleEndian.Uint32(src[bodyEnd:])
	if gotCRC := crc32.Checksum(src[:bodyEnd], stripeCRCTable); gotCRC != wantCRC {
		return Stripe{}, fmt.Errorf("%w: CRC32C mismatch", ErrCorrupt)
	}
	dirEnd := stripeHeaderBytes + colCount*8
	if dirEnd > bodyEnd {
		return Stripe{}, fmt.Errorf("%w: truncated column directory", ErrCorrupt)
	}
	expectedOff := uint32(dirEnd)
	for i := range colCount {
		off := binary.LittleEndian.Uint32(src[stripeHeaderBytes+i*8:])
		ln := binary.LittleEndian.Uint32(src[stripeHeaderBytes+i*8+4:])
		if off != expectedOff || ln == 0 || uint64(off)+uint64(ln) > uint64(bodyEnd) {
			return Stripe{}, fmt.Errorf("%w: invalid directory entry for col %d", ErrCorrupt, i)
		}
		expectedOff = off + ln
	}
	if int(expectedOff) != bodyEnd {
		return Stripe{}, fmt.Errorf("%w: trailing bytes before CRC", ErrCorrupt)
	}
	return Stripe{
		src:      src,
		schema:   schema,
		rowCount: int(rowCount),
		dirOff:   stripeHeaderBytes,
	}, nil
}

// RowCount returns the number of rows in the stripe.
func (s Stripe) RowCount() int { return s.rowCount }

func (s Stripe) columnBlock(col int) (codec ColumnCodec, nulls, body []byte, err error) {
	if s.schema == nil || col < 0 || col >= len(s.schema.cols) {
		return 0, nil, nil, ErrSchema
	}
	off := binary.LittleEndian.Uint32(s.src[s.dirOff+col*8:])
	ln := binary.LittleEndian.Uint32(s.src[s.dirOff+col*8+4:])
	blk := s.src[off : off+ln]
	if len(blk) < 1 {
		return 0, nil, nil, ErrCorrupt
	}
	tag := blk[0]
	if (tag & 0xf0) != 0 {
		return 0, nil, nil, fmt.Errorf("%w: non-zero block reserved bits", ErrCorrupt)
	}
	hasNulls := (tag & 1) != 0
	codec = ColumnCodec((tag >> 1) & 7)
	pos := 1
	if hasNulls {
		nb := bitmapBytes(s.rowCount)
		if len(blk)-pos < nb {
			return 0, nil, nil, fmt.Errorf("%w: truncated column NULL bitmap", ErrCorrupt)
		}
		nulls = blk[pos : pos+nb]
		if !unusedBitmapBitsZero(nulls, s.rowCount) {
			return 0, nil, nil, fmt.Errorf("%w: non-zero unused NULL bitmap bits", ErrCorrupt)
		}
		pos += nb
	}
	return codec, nulls, blk[pos:], nil
}

func (s Stripe) openColumnBlock(col int, want ColumnKind, allowTimestamp bool) (codec ColumnCodec, nulls, body []byte, err error) {
	if s.schema == nil || col < 0 || col >= len(s.schema.cols) {
		return 0, nil, nil, ErrSchema
	}
	kind := s.schema.cols[col].kind
	if kind != want && !(allowTimestamp && kind == ColTimestamp) {
		return 0, nil, nil, ErrType
	}
	return s.columnBlock(col)
}

func (s Stripe) openRowBlock(col, row int, want ColumnKind, allowTimestamp bool) (codec ColumnCodec, nulls, body []byte, err error) {
	if s.schema == nil || col < 0 || col >= len(s.schema.cols) {
		return 0, nil, nil, ErrSchema
	}
	kind := s.schema.cols[col].kind
	if kind != want && !(allowTimestamp && kind == ColTimestamp) {
		return 0, nil, nil, ErrType
	}
	if row < 0 || row >= s.rowCount {
		return 0, nil, nil, fmt.Errorf("%w: row %d out of range", ErrCorrupt, row)
	}
	return s.columnBlock(col)
}

func (s Stripe) checkNullAt(nulls []byte, row int) bool {
	return len(nulls) != 0 && (nulls[row>>3]&(1<<(uint(row)&7))) != 0
}

func (s Stripe) openDeltaFOR(nulls, body []byte, rows int) (firstV, minD int64, width uint8, firstNonNull int, packed []byte, err error) {
	if len(body) < 17 {
		return 0, 0, 0, 0, nil, ErrCorrupt
	}
	firstV = int64(binary.LittleEndian.Uint64(body[0:8]))
	minD = int64(binary.LittleEndian.Uint64(body[8:16]))
	width = body[16]
	if width > 64 {
		return 0, 0, 0, 0, nil, ErrCorrupt
	}
	for firstNonNull < rows && s.checkNullAt(nulls, firstNonNull) {
		firstNonNull++
	}
	if firstNonNull >= rows || len(body)-17 != packedBytes(rows-1-firstNonNull, int(width)) {
		return 0, 0, 0, 0, nil, ErrCorrupt
	}
	return firstV, minD, width, firstNonNull, body[17:], nil
}

// ReadRowInt64 projects a single int64/timestamp value without decoding the column.
func (s Stripe) ReadRowInt64(col, row int) (int64, bool, error) {
	codec, nulls, body, err := s.openRowBlock(col, row, ColInt64, true)
	if err != nil || s.checkNullAt(nulls, row) {
		return 0, err == nil, err
	}
	switch codec {
	case codecConst:
		if len(body) != 8 {
			return 0, false, ErrCorrupt
		}
		return int64(binary.LittleEndian.Uint64(body)), false, nil
	case codecFOR:
		if len(body) < 9 || body[8] > 64 || len(body)-9 != packedBytes(s.rowCount, int(body[8])) {
			return 0, false, ErrCorrupt
		}
		return int64(binary.LittleEndian.Uint64(body[0:8]) + readBits(body[9:], row*int(body[8]), int(body[8]))), false, nil
	case codecDeltaFOR:
		firstV, minD, width, firstNonNull, packed, err := s.openDeltaFOR(nulls, body, s.rowCount)
		if err != nil {
			return 0, false, err
		}
		if row == firstNonNull {
			return firstV, false, nil
		}
		cur := uint64(firstV)
		for i := firstNonNull + 1; i <= row; i++ {
			if !s.checkNullAt(nulls, i) {
				cur += uint64(minD) + readBits(packed, (i-(firstNonNull+1))*int(width), int(width))
			}
		}
		return int64(cur), false, nil
	default:
		return 0, false, ErrCorrupt
	}
}

func openTextDict(body []byte, rows int) (dictCount, endsOff, dataOff, codesOff int, ok bool) {
	if len(body) < 2 {
		return 0, 0, 0, 0, false
	}
	dictCount = int(binary.LittleEndian.Uint16(body[0:2]))
	if dictCount == 0 || dictCount > maxDictEntries {
		return 0, 0, 0, 0, false
	}
	endsOff = 2
	dataOff = endsOff + dictCount*4
	codesOff = len(body) - rows
	if dataOff > codesOff || codesOff < 0 {
		return 0, 0, 0, 0, false
	}
	return dictCount, endsOff, dataOff, codesOff, true
}

func textDictSpan(body []byte, endsOff, code int) (uint32, uint32) {
	var start uint32
	if code > 0 {
		start = binary.LittleEndian.Uint32(body[endsOff+(code-1)*4:])
	}
	return start, binary.LittleEndian.Uint32(body[endsOff+code*4:])
}

// ReadRowText projects a single text value into dst.
func (s Stripe) ReadRowText(dst []byte, col, row int, scratch *Scratch) ([]byte, bool, error) {
	codec, nulls, body, err := s.openRowBlock(col, row, ColText, false)
	if err != nil || s.checkNullAt(nulls, row) {
		return dst, err == nil, err
	}
	switch codec {
	case codecTextDict:
		dictCount, endsOff, dataOff, codesOff, ok := openTextDict(body, s.rowCount)
		if !ok {
			return dst, false, ErrCorrupt
		}
		code := int(body[codesOff+row])
		if code >= dictCount {
			return dst, false, ErrCorrupt
		}
		start, end := textDictSpan(body, endsOff, code)
		if end < start || end > uint32(codesOff-dataOff) {
			return dst, false, ErrCorrupt
		}
		return append(dst, body[dataOff+int(start):dataOff+int(end)]...), false, nil
	case codecStructural:
		if scratch == nil {
			scratch = &Scratch{}
		}
		if err := structural.DecodeStructuralColumnInto(&scratch.structCol, body); err != nil {
			return dst, false, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		out, err := scratch.structCol.DecodeRow(dst, row)
		if err != nil {
			return dst, false, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		return out, false, nil
	default:
		return dst, false, ErrCorrupt
	}
}

// ProjectInt64ColumnInto decodes one int64/timestamp column with zero heap allocs warm.
func (s Stripe) ProjectInt64ColumnInto(dst []int64, nullsDst []byte, col int) ([]int64, []byte, error) {
	codec, nulls, body, err := s.openColumnBlock(col, ColInt64, true)
	if err != nil {
		return nil, nil, err
	}
	n := s.rowCount
	dst = ensureSlice(dst, n)
	nullsDst = copyNullBitmapInto(nullsDst, nulls, n)
	switch codec {
	case codecConst:
		if n == 0 {
			if len(body) != 0 {
				return nil, nil, ErrCorrupt
			}
			return dst, nullsDst, nil
		}
		if len(body) != 8 {
			return nil, nil, ErrCorrupt
		}
		val := int64(binary.LittleEndian.Uint64(body))
		for i := range n {
			if s.checkNullAt(nulls, i) {
				dst[i] = 0
			} else {
				dst[i] = val
			}
		}
		return dst, nullsDst, nil
	case codecFOR:
		if len(body) < 9 || body[8] > 64 || len(body)-9 != packedBytes(n, int(body[8])) {
			return nil, nil, ErrCorrupt
		}
		minV, width, packed := binary.LittleEndian.Uint64(body[0:8]), body[8], body[9:]
		for i := range n {
			if s.checkNullAt(nulls, i) {
				dst[i] = 0
			} else {
				dst[i] = int64(minV + readBits(packed, i*int(width), int(width)))
			}
		}
		return dst, nullsDst, nil
	case codecDeltaFOR:
		firstV, minD, width, firstNonNull, packed, err := s.openDeltaFOR(nulls, body, n)
		if err != nil {
			return nil, nil, err
		}
		clear(dst[:firstNonNull])
		cur := uint64(firstV)
		dst[firstNonNull] = firstV
		for i := firstNonNull + 1; i < n; i++ {
			if s.checkNullAt(nulls, i) {
				dst[i] = 0
				continue
			}
			cur += uint64(minD) + readBits(packed, (i-(firstNonNull+1))*int(width), int(width))
			dst[i] = int64(cur)
		}
		return dst, nullsDst, nil
	default:
		return nil, nil, ErrCorrupt
	}
}

// ProjectFloat64ColumnInto decodes one float64 column via ALP with zero allocs warm.
func (s Stripe) ProjectFloat64ColumnInto(dst []float64, nullsDst []byte, col int, scratch *Scratch) ([]float64, []byte, error) {
	codec, nulls, body, err := s.openColumnBlock(col, ColFloat64, false)
	if err != nil {
		return nil, nil, err
	}
	if codec != codecALP {
		return nil, nil, ErrCorrupt
	}
	if scratch == nil {
		scratch = &Scratch{}
	}
	rest, err := alp.OpenALP(body, &scratch.alpView)
	if err != nil || len(rest) != 0 {
		return nil, nil, ErrCorrupt
	}
	dst, err = scratch.alpView.DecodeALPFloat64Into(dst[:0], &scratch.alp)
	if err != nil || len(dst) != s.rowCount {
		return nil, nil, ErrCorrupt
	}
	nullsDst = copyNullBitmapInto(nullsDst, nulls, s.rowCount)
	return dst, nullsDst, nil
}

// ProjectBoolColumnInto decodes one packed bool column with zero allocs warm.
func (s Stripe) ProjectBoolColumnInto(dst []bool, nullsDst []byte, col int) ([]bool, []byte, error) {
	codec, nulls, body, err := s.openColumnBlock(col, ColBool, false)
	if err != nil {
		return nil, nil, err
	}
	n := s.rowCount
	if codec != codecBoolPack || len(body) != bitmapBytes(n) || !unusedBitmapBitsZero(body, n) {
		return nil, nil, ErrCorrupt
	}
	dst = ensureSlice(dst, n)
	for i := range n {
		if s.checkNullAt(nulls, i) {
			dst[i] = false
		} else {
			dst[i] = (body[i>>3] & (1 << (uint(i) & 7))) != 0
		}
	}
	return dst, copyNullBitmapInto(nullsDst, nulls, n), nil
}

// ProjectUUIDColumnInto decodes one UUID column with zero allocs warm.
func (s Stripe) ProjectUUIDColumnInto(dst [][16]byte, nullsDst []byte, col int) ([][16]byte, []byte, error) {
	codec, nulls, body, err := s.openColumnBlock(col, ColUUID, false)
	if err != nil {
		return nil, nil, err
	}
	n := s.rowCount
	dst = ensureSlice(dst, n)
	switch codec {
	case codecConst:
		if len(body) != 16 {
			return nil, nil, ErrCorrupt
		}
		if n > 0 {
			var u [16]byte
			copy(u[:], body)
			for i := range n {
				if s.checkNullAt(nulls, i) {
					dst[i] = [16]byte{}
				} else {
					dst[i] = u
				}
			}
		}
	case codecUUIDRaw:
		if len(body) != n*16 {
			return nil, nil, ErrCorrupt
		}
		for i := range n {
			if s.checkNullAt(nulls, i) {
				dst[i] = [16]byte{}
			} else {
				copy(dst[i][:], body[i*16:i*16+16])
			}
		}
	default:
		return nil, nil, ErrCorrupt
	}
	return dst, copyNullBitmapInto(nullsDst, nulls, n), nil
}

// ProjectTextColumnInto decodes one text column with zero heap allocs warm.
func (s Stripe) ProjectTextColumnInto(dstBytes []byte, dstSpans [][]byte, nullsDst []byte, col int, scratch *Scratch) ([]byte, [][]byte, []byte, error) {
	codec, nulls, body, err := s.openColumnBlock(col, ColText, false)
	if err != nil {
		return nil, nil, nil, err
	}
	n := s.rowCount
	dstSpans = ensureSlice(dstSpans, n)
	nullsDst = copyNullBitmapInto(nullsDst, nulls, n)
	switch codec {
	case codecTextDict:
		dictCount, endsOff, dataOff, codesOff, ok := openTextDict(body, n)
		if !ok {
			return nil, nil, nil, ErrCorrupt
		}
		data := body[dataOff:codesOff]
		codes := body[codesOff:]
		var prev uint32
		for d := range dictCount {
			end := binary.LittleEndian.Uint32(body[endsOff+d*4:])
			if end < prev || end > uint32(len(data)) {
				return nil, nil, nil, ErrCorrupt
			}
			prev = end
		}
		if int(prev) != len(data) {
			return nil, nil, nil, ErrCorrupt
		}
		for i := range n {
			if s.checkNullAt(nulls, i) {
				dstSpans[i] = nil
				continue
			}
			code := int(codes[i])
			if code >= dictCount {
				return nil, nil, nil, ErrCorrupt
			}
			st, en := textDictSpan(body, endsOff, code)
			dstSpans[i] = data[st:en]
		}
		return dstBytes, dstSpans, nullsDst, nil
	case codecStructural:
		if scratch == nil {
			scratch = &Scratch{}
		}
		if err := structural.DecodeStructuralColumnInto(&scratch.structCol, body); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		if scratch.structCol.Len() != n {
			return nil, nil, nil, ErrCorrupt
		}
		dstBytes, dstSpans, err = scratch.structCol.DecodeAllInto(dstBytes[:0], dstSpans[:0], &scratch.structural)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		if len(nulls) != 0 {
			for i := range n {
				if s.checkNullAt(nulls, i) {
					dstSpans[i] = nil
				}
			}
		}
		return dstBytes, dstSpans, nullsDst, nil
	default:
		return nil, nil, nil, ErrCorrupt
	}
}

func copyNullBitmapInto(dst, src []byte, rows int) []byte {
	if len(src) == 0 {
		return dst[:0]
	}
	nb := bitmapBytes(rows)
	dst = ensureSlice(dst, nb)
	copy(dst, src[:nb])
	return dst
}
