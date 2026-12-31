package columnbatch

import (
	"encoding/binary"

	"github.com/thesyncim/vibekit/crc32c"
)

// StripeDirectory borrows an immutable, checksummed prefix. Each 12-byte
// entry describes one contiguous name + payload span. End offsets are
// absolute within the stripe. The previous end supplies the next start.
type StripeDirectory struct {
	prefix     []byte
	rows, cols int
}

func (d StripeDirectory) Rows() int    { return d.rows }
func (d StripeDirectory) NumCols() int { return d.cols }

func directorySize(n int) int { return StripeHeaderSize + n*StripeEntrySize }

// StripeDirectorySize checks the fixed header before allocating a prefix.
func StripeDirectorySize(header []byte) (int, error) {
	cols, _, err := stripeDimensions(header, true)
	if err != nil {
		return 0, err
	}
	return directorySize(cols), nil
}

func directoryCRC(prefix []byte) uint32 {
	return crc32c.Update(crc32c.Checksum(prefix[:12]), prefix[StripeHeaderSize:])
}

func putStripeEntry(dst []byte, end int, typ ColType, enc Encoding, flags uint8, scale int8, span []byte, nameLen int) {
	binary.LittleEndian.PutUint32(dst, uint32(end))
	binary.LittleEndian.PutUint32(dst[4:], crc32c.Checksum(span))
	// 9 bits name length, 2 validity flags, 3 type bits, 2 reserved.
	binary.LittleEndian.PutUint16(dst[8:], uint16(nameLen)|uint16(flags)<<9|uint16(typ)<<11)
	dst[10], dst[11] = byte(enc), byte(scale)
}

// stripeSpan is only called on a checked directory with an in-range index.
func stripeSpan(prefix []byte, i int) stripeColSpan {
	pos := directorySize(i)
	start := 0
	if i == 0 {
		start = directorySize(int(binary.LittleEndian.Uint32(prefix[4:])))
	} else {
		start = int(binary.LittleEndian.Uint32(prefix[pos-StripeEntrySize:]))
	}
	e := prefix[pos : pos+StripeEntrySize]
	meta := binary.LittleEndian.Uint16(e[8:])
	nameEnd := start + int(meta&511)
	return stripeColSpan{nameStart: start, nameEnd: nameEnd, payloadStart: nameEnd,
		payloadEnd: int(binary.LittleEndian.Uint32(e)), colType: ColType(meta >> 11), enc: Encoding(e[10]), colFlags: uint8(meta>>9) & 3, scale: int8(e[11])}
}

func checkSpan(prefix []byte, i int, span []byte) error {
	if crc32c.Checksum(span) != binary.LittleEndian.Uint32(prefix[directorySize(i)+4:]) {
		return ErrBadCRC
	}
	return nil
}

// OpenStripeDirectory checks the complete prefix against the length of the
// enclosing stripe. The caller must keep prefix immutable for the view lifetime.
// Payload CRCs are checked when DecodeChunkInto reads the selected columns.
func OpenStripeDirectory(prefix []byte, total int) (StripeDirectory, error) {
	return openDirectory(prefix, total, true, true, false)
}

func openDirectory(src []byte, total int, wide, verify, full bool) (StripeDirectory, error) {
	var d StripeDirectory
	cols, rows, err := stripeDimensions(src, wide)
	if err != nil {
		return d, err
	}
	size := directorySize(cols)
	if size > len(src) || size > total || uint64(total) > 1<<32-1 {
		return d, ErrCorruptStream
	}
	prefix := src[:size:size]
	if verify && directoryCRC(prefix) != binary.LittleEndian.Uint32(src[12:16]) {
		return d, ErrBadCRC
	}
	end := size
	for i := range cols {
		sp := stripeSpan(prefix, i)
		// Check differences before slicing, including on 32-bit platforms.
		if sp.payloadEnd < end || sp.payloadEnd > total || sp.nameEnd < end || sp.nameEnd > sp.payloadEnd || sp.nameEnd-end > stripeMaxColName {
			return d, ErrCorruptStream
		}
		if !sp.colType.Valid() {
			return d, ErrInvalidColumn
		}
		if !sp.enc.valid() {
			return d, ErrInvalidEncoding
		}
		if sp.colFlags == colFlagKnown {
			return d, ErrBadFlags
		}
		if sp.colFlags == 0 && sp.payloadEnd-sp.payloadStart < NullWords(rows)*8 {
			return d, ErrCorruptStream
		}
		if full && verify {
			if err := checkSpan(prefix, i, src[end:sp.payloadEnd]); err != nil {
				return d, err
			}
		}
		end = sp.payloadEnd
	}
	if end != total {
		return d, ErrCorruptStream
	}
	return StripeDirectory{prefix: prefix, rows: rows, cols: cols}, nil
}

func parseStripeHeader(src []byte, wide, verify bool) (int, int, error) {
	d, err := openDirectory(src, len(src), wide, verify, true)
	return d.cols, d.rows, err
}

// DecodeChunkInto reads one projected column at a time. read returns exactly
// size bytes at offset, valid until the next call. The output owns its values.
// A nil projection selects all columns. An empty projection reads no payloads.
func (d StripeDirectory) DecodeChunkInto(dst *Batch, start, count int, cols []int, sc *CompressedOpScratch, read func(offset, size int) ([]byte, error)) error {
	if dst == nil || d.prefix == nil || read == nil {
		return ErrInvalidBatch
	}
	if start < 0 || start > d.rows || count < 0 || count > MaxBatchRows || count > d.rows-start {
		return ErrBoundsExceeded
	}
	n, err := projectionSize(cols, d.cols)
	if err != nil {
		return err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	dst.prepareDecode(count, n)
	for k := range n {
		i := k
		if cols != nil {
			i = cols[k]
		}
		sp := stripeSpan(d.prefix, i)
		size := sp.payloadEnd - sp.nameStart
		span, err := read(sp.nameStart, size)
		if err == nil && len(span) != size {
			err = ErrCorruptStream
		}
		if err == nil {
			err = checkSpan(d.prefix, i, span)
		}
		if err == nil {
			sp.nameEnd -= sp.nameStart
			sp.nameStart = 0
			sp.payloadStart = sp.nameEnd
			sp.payloadEnd = size
			err = dst.decodeChunkColumn(&dst.Cols[k], span[:size:size], &sp, d.rows, start, count, &sc.wideBatch, &sc.wideCol)
		}
		if err != nil {
			dst.Reset()
			return err
		}
	}
	return nil
}
