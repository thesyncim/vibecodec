package structural

import (
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/swar"
)

const compactStreamHeader = 12

// RawOffsetIndex describes a block-checkpointed variable-length row offset directory.
type RawOffsetIndex = rawOffsetIndex

// EncodeRawOffsetsFromLens appends a compact offset directory for the given row lengths.
func EncodeRawOffsetsFromLens(dst []byte, lens []int) []byte {
	return encodeRawOffsetsFromLens(dst, lens)
}

// ParseRawOffsets decodes a block-checkpointed offset directory for rows entries.
func ParseRawOffsets(src []byte, rows int) (RawOffsetIndex, []byte, error) {
	return parseRawOffsets(src, rows)
}

// OffsetBlockRows is the checkpoint stride of RawOffsetIndex base offsets.
const OffsetBlockRows = structuralOffsetBlockRows

// Rows returns the number of rows indexed by idx.
func (idx RawOffsetIndex) Rows() int {
	return idx.rows
}

// LenWidth returns the byte width (1, 2, or 4) of each row-length entry.
func (idx RawOffsetIndex) LenWidth() uint8 {
	return idx.lenWidth
}

// Bases returns the little-endian block-base offset table.
func (idx RawOffsetIndex) Bases() []byte {
	return idx.bases
}

// Lens returns the packed row-length table.
func (idx RawOffsetIndex) Lens() []byte {
	return idx.lens
}

// RowSpan returns the [start, end) byte bounds for row within dataLen.
func (idx RawOffsetIndex) RowSpan(row, dataLen int) (int, int, error) {
	return idx.rowSpan(row, dataLen)
}

// RowLen returns the byte length of row r.
func (idx RawOffsetIndex) RowLen(r int) int {
	return idx.rowLen(r)
}

// RowBounds returns (start, end, ok) for row r without error allocation.
func (idx RawOffsetIndex) RowBounds(r int) (int, int, bool) {
	return idx.rowBounds(r)
}

// TotalBytes returns the total data length covered by the offset directory.
func (idx RawOffsetIndex) TotalBytes() (int, bool) {
	return idx.totalBytes()
}

// Validate checks that every row span fits cleanly inside dataLen.
func (idx RawOffsetIndex) Validate(dataLen int) error {
	return idx.validate(dataLen)
}

func countCompactPacked7EqualImpl(data []byte, count int, want uint64) int {
	return swar.CountEqual7(data, count, want)
}
func countCompactPacked7BetweenImpl(data []byte, count int, lo, hi uint64) int {
	return swar.CountBetween7(data, count, lo, hi)
}
func countCompactPacked8EqualImpl(data []byte, count int, want uint64) int {
	return swar.CountEqual8(data, count, want)
}
func countCompactPacked8BetweenImpl(data []byte, count int, lo, hi uint64) int {
	return swar.CountBetween8(data, count, lo, hi)
}
func countCompactPacked10EqualImpl(data []byte, count int, want uint64) int {
	return swar.CountEqual10(data, count, want)
}
func countCompactPacked10BetweenImpl(data []byte, count int, lo, hi uint64) int {
	return swar.CountBetween10(data, count, lo, hi)
}
func countCompactPacked16EqualImpl(data []byte, count int, want uint64) int {
	return swar.CountEqual16(data, count, want)
}
func countCompactPacked16BetweenImpl(data []byte, count int, lo, hi uint64) int {
	return swar.CountBetween16(data, count, lo, hi)
}

// CountRangeU32 counts little-endian uint32 lanes in data[:rows*4] whose value
// lies in the inclusive interval [lo, hi], using AVX2/NEON SIMD when available
// and falling back to scalar code otherwise.
func CountRangeU32(data []byte, rows int, lo, hi uint32) int {
	return countStructuralRangeU32Impl(data, rows, lo, hi)
}

// ClearBorrowed drops borrowed input references held inside s while retaining
// owned buffer capacities for zero-allocation reuse.
func (s *StructuralScratch) ClearBorrowed() {
	if s == nil {
		return
	}
	s.fsst.ClearBorrowed()
}

// RetainedBytes reports the approximate capacity held by owned scratch slices
// so callers can enforce pool retention budgets. Returns 0 if s is nil.
func (s *StructuralScratch) RetainedBytes() int {
	if s == nil {
		return 0
	}
	return cap(s.rawBuf) + cap(s.candBuf) +
		8*cap(s.tsValues) +
		cap(s.uuidRaws) + cap(s.uuidBits) + cap(s.ipRaws) +
		8*cap(s.decodeEnds) +
		s.fsst.RetainedBytes() +
		s.alp.RetainedBytes()
}

func decodedFSSTLen(dec *structuralfsst.Decoder, src []byte) int {
	lens := dec.Lens()
	n := 0
	for p := 0; p < len(src); {
		code := src[p]
		if code == structuralfsst.EscapeCode {
			n++
			p += 2
			continue
		}
		n += int(lens[code])
		p++
	}
	return n
}

func (c *StructuralColumn) parseFSSTMode(body []byte, validate bool) error {
	if err := c.fsst.ParseMode(body, c.rows, validate); err != nil {
		return ErrStructuralCorrupt
	}
	return nil
}
