// Package structuralfsst implements a pure-Go, zero-CGO, SIMD-accelerated
// structural FSST string-column codec with 16-row block-indexed O(1) random
// access, fail-closed validation, and a 2-hit decoder cache.
package structuralfsst

import (
	"encoding/binary"
	"errors"
)

// StructuralKind identifies the lossless binary representation chosen for a
// string column.
type StructuralKind uint8

const (
	// StructuralRaw stores row bytes directly with 16-row block offsets.
	StructuralRaw StructuralKind = iota
	// StructuralTimestamp is reserved for structural timestamp frames.
	StructuralTimestamp
	// StructuralUUID is reserved for structural UUID frames.
	StructuralUUID
	// StructuralIP is reserved for structural IP frames.
	StructuralIP
	// StructuralFSST stores strings compressed with a per-column FSST symbol
	// table (1..8 byte symbols, code 255 escape) and O(1) random-access decode.
	StructuralFSST
)

func (k StructuralKind) String() string {
	switch k {
	case StructuralRaw:
		return "raw"
	case StructuralFSST:
		return "fsst"
	default:
		return "unknown"
	}
}

const (
	structuralMagic0  = 'V'
	structuralMagic1  = 'S'
	structuralVersion = 1
	structuralHdrLen  = 8 // magic(2) + version(1) + kind(1) + rows(4)

	structuralOffsetBlockRows = 16
	structuralMaxRows         = 1 << 24 // 16M rows/column safety bound
)

var (
	// ErrStructuralCorrupt is returned when a structural FSST column fails validation.
	ErrStructuralCorrupt = errors.New("structuralfsst: corrupt structural column")
	// ErrStructuralRowOutOfRange is returned for an invalid row index.
	ErrStructuralRowOutOfRange = errors.New("structuralfsst: row out of range")
	// ErrStructuralWrongKind is returned when a frame is not raw or FSST.
	ErrStructuralWrongKind = errors.New("structuralfsst: unsupported structural column kind")
)

// Scratch holds reusable encoder buffers for zero-alloc warm FSST encoding.
type Scratch struct {
	fsst fsstScratch
}

// Column provides fail-closed O(1) random-access decoding over an encoded
// StructuralFSST or StructuralRaw string column without allocating per row.
type Column struct {
	kind    StructuralKind
	rows    int
	rawOff  rawOffsetIndex
	rawData []byte
	fsst    fsstDecoder
}

// Kind returns the physical encoding kind of the opened column.
func (c *Column) Kind() StructuralKind { return c.kind }

// Rows returns the number of rows in the opened column.
func (c *Column) Rows() int { return c.rows }

// EncodeInto encodes rows into dst using FSST if compression saves space, or
// falls back to StructuralRaw with 16-row offset checkpoints.
func EncodeInto(dst []byte, rows [][]byte, sc *Scratch) ([]byte, StructuralKind) {
	if sc == nil {
		sc = &Scratch{}
	}
	start := len(dst)
	if len(rows) > 0 && len(rows) <= structuralMaxRows {
		if out, ok := tryEncodeFSST(dst, rows, &sc.fsst); ok {
			return out, StructuralFSST
		}
	}
	dst = dst[:start]
	dst = appendStructuralHeader(dst, StructuralRaw, len(rows))
	dst = encodeRawOffsets(dst, rows)
	for _, r := range rows {
		dst = append(dst, r...)
	}
	return dst, StructuralRaw
}

// EncodeBoundedInto attempts FSST encoding only when the complete framed output
// fits strictly within maxBytes.
func EncodeBoundedInto(dst []byte, rows [][]byte, maxBytes int, sc *Scratch) ([]byte, bool) {
	if len(rows) == 0 || len(rows) > structuralMaxRows || maxBytes <= structuralHdrLen {
		return nil, false
	}
	if sc == nil {
		sc = &Scratch{}
	}
	return tryEncodeFSSTBounded(dst, rows, maxBytes, &sc.fsst)
}

// Open validates and parses a StructuralFSST or StructuralRaw frame into a new Column.
func Open(src []byte) (*Column, error) {
	var c Column
	if err := OpenInto(&c, src); err != nil {
		return nil, err
	}
	return &c, nil
}

// OpenInto validates and parses a StructuralFSST or StructuralRaw frame into dst.
func OpenInto(dst *Column, src []byte) error {
	if !hasStructuralHeader(src) {
		return ErrStructuralCorrupt
	}
	kind := StructuralKind(src[3])
	rowCount := int(binary.LittleEndian.Uint32(src[4:8]))
	if rowCount > structuralMaxRows {
		return ErrStructuralCorrupt
	}
	body := src[structuralHdrLen:]
	*dst = Column{kind: kind, rows: rowCount}
	switch kind {
	case StructuralRaw:
		idx, data, err := parseRawOffsets(body, rowCount)
		if err != nil {
			return err
		}
		if err := idx.validate(len(data)); err != nil {
			return err
		}
		dst.rawOff = idx
		dst.rawData = data
		return nil
	case StructuralFSST:
		return dst.fsst.parseMode(body, rowCount, true)
	default:
		return ErrStructuralWrongKind
	}
}

// DecodeRow appends the decoded bytes of row to dst.
func (c *Column) DecodeRow(dst []byte, row int) ([]byte, error) {
	if c == nil || row < 0 || row >= c.rows {
		return dst, ErrStructuralRowOutOfRange
	}
	switch c.kind {
	case StructuralRaw:
		s, e, err := c.rawOff.rowSpan(row, len(c.rawData))
		if err != nil {
			return dst, err
		}
		return append(dst, c.rawData[s:e]...), nil
	case StructuralFSST:
		s, e, err := c.fsst.offsets.rowSpan(row, len(c.fsst.data))
		if err != nil {
			return dst, err
		}
		return c.fsst.decode(dst, c.fsst.data[s:e]), nil
	default:
		return dst, ErrStructuralWrongKind
	}
}

// AppendQuotedAdmitted decodes one row of an admitted StructuralFSST frame
// directly into dst wrapped in double quotes without caching.
func AppendQuotedAdmitted(dst, src []byte, row int) (out []byte, handled bool, ok bool) {
	return appendStructuralFSSTQuotedAdmitted(dst, src, row)
}

func hasStructuralHeader(src []byte) bool {
	return len(src) >= structuralHdrLen && src[0] == structuralMagic0 &&
		src[1] == structuralMagic1 && src[2] == structuralVersion
}

func appendStructuralHeader(dst []byte, kind StructuralKind, rows int) []byte {
	dst = append(dst, structuralMagic0, structuralMagic1, structuralVersion, byte(kind))
	return binary.LittleEndian.AppendUint32(dst, uint32(rows))
}

// rawOffsetIndex encodes per-row byte lengths using 16-row uint32 checkpoints
// plus uniform 1-, 2-, or 4-byte row lengths (1.25 B/row for typical strings).
type rawOffsetIndex struct {
	lenWidth uint8 // 1, 2, or 4
	rows     int
	bases    []byte // ceil(rows/16) * 4 bytes
	lens     []byte // rows * lenWidth bytes
}

func encodeRawOffsetsFromLens(dst []byte, lens []int) []byte {
	maxLen := 0
	for _, l := range lens {
		if l > maxLen {
			maxLen = l
		}
	}
	lenWidth := uint8(1)
	if maxLen > 0xFFFF {
		lenWidth = 4
	} else if maxLen > 0xFF {
		lenWidth = 2
	}
	dst = append(dst, lenWidth)
	blocks := (len(lens) + structuralOffsetBlockRows - 1) / structuralOffsetBlockRows
	pos := uint32(0)
	for b := range blocks {
		dst = binary.LittleEndian.AppendUint32(dst, pos)
		end := min(len(lens), (b+1)*structuralOffsetBlockRows)
		for i := b * structuralOffsetBlockRows; i < end; i++ {
			pos += uint32(lens[i])
		}
	}
	switch lenWidth {
	case 1:
		for _, l := range lens {
			dst = append(dst, byte(l))
		}
	case 2:
		for _, l := range lens {
			dst = binary.LittleEndian.AppendUint16(dst, uint16(l))
		}
	case 4:
		for _, l := range lens {
			dst = binary.LittleEndian.AppendUint32(dst, uint32(l))
		}
	}
	return dst
}

func encodeRawOffsets(dst []byte, rows [][]byte) []byte {
	maxLen := 0
	for _, r := range rows {
		if len(r) > maxLen {
			maxLen = len(r)
		}
	}
	lenWidth := uint8(1)
	if maxLen > 0xFFFF {
		lenWidth = 4
	} else if maxLen > 0xFF {
		lenWidth = 2
	}
	dst = append(dst, lenWidth)
	blocks := (len(rows) + structuralOffsetBlockRows - 1) / structuralOffsetBlockRows
	pos := uint32(0)
	for b := range blocks {
		dst = binary.LittleEndian.AppendUint32(dst, pos)
		end := min(len(rows), (b+1)*structuralOffsetBlockRows)
		for i := b * structuralOffsetBlockRows; i < end; i++ {
			pos += uint32(len(rows[i]))
		}
	}
	switch lenWidth {
	case 1:
		for _, r := range rows {
			dst = append(dst, byte(len(r)))
		}
	case 2:
		for _, r := range rows {
			dst = binary.LittleEndian.AppendUint16(dst, uint16(len(r)))
		}
	case 4:
		for _, r := range rows {
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(r)))
		}
	}
	return dst
}

func parseRawOffsets(src []byte, rows int) (rawOffsetIndex, []byte, error) {
	if len(src) < 1 {
		return rawOffsetIndex{}, nil, ErrStructuralCorrupt
	}
	lenWidth := src[0]
	if lenWidth != 1 && lenWidth != 2 && lenWidth != 4 {
		return rawOffsetIndex{}, nil, ErrStructuralCorrupt
	}
	src = src[1:]
	if uint64(rows) > 1<<32-1 {
		return rawOffsetIndex{}, nil, ErrStructuralCorrupt
	}
	blocks := (uint64(rows) + structuralOffsetBlockRows - 1) / structuralOffsetBlockRows
	basesBytes := blocks * 4
	lensBytes := uint64(rows) * uint64(lenWidth)
	if basesBytes+lensBytes > uint64(len(src)) {
		return rawOffsetIndex{}, nil, ErrStructuralCorrupt
	}
	idx := rawOffsetIndex{
		lenWidth: lenWidth,
		rows:     rows,
		bases:    src[:basesBytes],
		lens:     src[basesBytes : basesBytes+lensBytes],
	}
	return idx, src[basesBytes+lensBytes:], nil
}

func (idx rawOffsetIndex) rowSpan(row, dataLen int) (int, int, error) {
	block := row / structuralOffsetBlockRows
	startInBlock := block * structuralOffsetBlockRows
	off := uint64(binary.LittleEndian.Uint32(idx.bases[block*4:]))
	var rlen uint64
	switch idx.lenWidth {
	case 1:
		for i := startInBlock; i < row; i++ {
			off += uint64(idx.lens[i])
		}
		rlen = uint64(idx.lens[row])
	case 2:
		for i := startInBlock; i < row; i++ {
			off += uint64(binary.LittleEndian.Uint16(idx.lens[i*2:]))
		}
		rlen = uint64(binary.LittleEndian.Uint16(idx.lens[row*2:]))
	case 4:
		for i := startInBlock; i < row; i++ {
			off += uint64(binary.LittleEndian.Uint32(idx.lens[i*4:]))
		}
		rlen = uint64(binary.LittleEndian.Uint32(idx.lens[row*4:]))
	default:
		return 0, 0, ErrStructuralCorrupt
	}
	if off+rlen > uint64(dataLen) || off+rlen < off {
		return 0, 0, ErrStructuralCorrupt
	}
	return int(off), int(off + rlen), nil
}

func (idx rawOffsetIndex) validate(dataLen int) error {
	total := uint64(0)
	for i := range idx.rows {
		if i%structuralOffsetBlockRows == 0 {
			want := uint64(binary.LittleEndian.Uint32(idx.bases[(i/structuralOffsetBlockRows)*4:]))
			if want != total {
				return ErrStructuralCorrupt
			}
		}
		var rlen uint64
		switch idx.lenWidth {
		case 1:
			rlen = uint64(idx.lens[i])
		case 2:
			rlen = uint64(binary.LittleEndian.Uint16(idx.lens[i*2:]))
		case 4:
			rlen = uint64(binary.LittleEndian.Uint32(idx.lens[i*4:]))
		}
		if rlen > uint64(dataLen)-total {
			return ErrStructuralCorrupt
		}
		total += rlen
	}
	if total != uint64(dataLen) {
		return ErrStructuralCorrupt
	}
	return nil
}
