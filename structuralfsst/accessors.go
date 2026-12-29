package structuralfsst

import (
	"encoding/binary"
	"slices"
)

const (
	// HeaderLen is the byte length of the VS v1 frame header.
	HeaderLen = structuralHdrLen
	// OffsetBlockRows is the number of rows per uint32 offset checkpoint.
	OffsetBlockRows = structuralOffsetBlockRows
	// MaxRows is the safety bound on rows in a VS v1 frame.
	MaxRows = structuralMaxRows
	// EscapeCode marks a literal escaped byte in an FSST code stream.
	EscapeCode = fsstEscapeCode
	// MaxSymbols is the maximum number of symbols in an FSST symbol table.
	MaxSymbols = fsstMaxSymbols
	// MaxSymLen is the maximum byte length of a single FSST symbol.
	MaxSymLen = fsstMaxSymLen
)

// OffsetIndex indexes variable-length rows with 16-row uint32 checkpoints and
// uniform 1-, 2-, or 4-byte row lengths.
type OffsetIndex = rawOffsetIndex

// Table is a reusable FSST encoder symbol table supporting fast length-stratified
// greedy matching and zero-allocation resets.
type Table = fsstTable

// Decoder is a compact parsed FSST symbol table and optional row offset index.
type Decoder = fsstDecoder

// CachedDecoder is an immutable, pointer-free (noscan) parsed FSST symbol
// table suitable for lock-free sharing across readers.
type CachedDecoder = fsstCachedDecoder

// HasHeader reports whether src begins with a valid VS v1 frame header.
func HasHeader(src []byte) bool {
	return hasStructuralHeader(src)
}

// AppendHeader appends an 8-byte VS v1 frame header for kind and rows to dst.
func AppendHeader(dst []byte, kind StructuralKind, rows int) []byte {
	return appendStructuralHeader(dst, kind, rows)
}

// SymbolHeaderSize validates the serialized FSST symbol table header at the
// start of body and returns its byte length, or 0 if corrupt. A valid empty
// table occupies 1 byte.
func SymbolHeaderSize(body []byte) int {
	return fsstSymbolHeaderSize(body)
}

// SerializedHeader extracts a valid non-empty VS v1 FSST symbol table header
// prefix from src for encoder hint reuse.
func SerializedHeader(src []byte) ([]byte, bool) {
	return fsstSerializedHeader(src)
}

// Mask returns the little-endian byte mask for a symbol of length l (0..MaxSymLen).
// Returns 0 if l > MaxSymLen.
func Mask(l uint8) uint64 {
	if int(l) >= len(fsstMasks) {
		return 0
	}
	return fsstMask(l)
}

// LoadUpTo8 loads up to 8 bytes from src in little-endian order.
func LoadUpTo8(src []byte) uint64 {
	return loadUpTo8(src)
}

// NextEscape returns the index of the first EscapeCode byte in src, or
// len(src) if none is present. Uses AVX2/NEON SIMD when available and falls
// back to scalar code otherwise.
func NextEscape(src []byte) int {
	return fsstNextEscapeImpl(src)
}

// DecodeWithTables appends one compressed FSST row decoded via caller-supplied
// symbol and length lookup tables to dst.
func DecodeWithTables(dst, src []byte, syms *[256]uint64, lens *[256]uint8) []byte {
	return fsstDecodeWithTables(dst, src, syms, lens)
}

// DecodedLenWithTables returns the exact decoded byte length of one compressed
// FSST row using lens without allocating.
func DecodedLenWithTables(src []byte, lens *[256]uint8) int {
	n := 0
	for p := 0; p < len(src); {
		code := src[p]
		if code == fsstEscapeCode {
			if p+1 >= len(src) {
				return n
			}
			n++
			p += 2
			continue
		}
		n += int(lens[code])
		p++
	}
	return n
}

// ValidateOffsets verifies the offset directory and ensures every FSST code and
// escape byte sequence is valid within its row bounds. When symCnt == MaxSymbols
// it uses the SIMD escape scanner directly.
func ValidateOffsets(idx OffsetIndex, data []byte, symCnt int) error {
	if err := idx.validate(len(data)); err != nil {
		return err
	}
	if symCnt == MaxSymbols {
		for row := range idx.rows {
			s, e, err := idx.rowSpan(row, len(data))
			if err != nil {
				return err
			}
			for p := s; p < e; {
				esc := p + NextEscape(data[p:e])
				if esc >= e {
					break
				}
				if esc+1 >= e {
					return ErrStructuralCorrupt
				}
				p = esc + 2
			}
		}
		return nil
	}
	for row := range idx.rows {
		s, e, err := idx.rowSpan(row, len(data))
		if err != nil {
			return err
		}
		for p := s; p < e; {
			code := data[p]
			if code == EscapeCode {
				if p+1 >= e {
					return ErrStructuralCorrupt
				}
				p += 2
				continue
			}
			if int(code) >= symCnt {
				return ErrStructuralCorrupt
			}
			p++
		}
	}
	return nil
}

// BuildSampleInto builds a bounded <=16 KiB training sample from rows into dst.
func BuildSampleInto(dst, rows [][]byte) [][]byte {
	return buildFSSTSampleInto(dst, rows)
}

// TryEncodeInto attempts to encode rows as a StructuralFSST frame into dst,
// returning (nil, false) when FSST is inapplicable (empty, too small, or no
// useful symbol table).
func TryEncodeInto(dst []byte, rows [][]byte, sc *Scratch) ([]byte, bool) {
	if len(rows) == 0 || len(rows) > structuralMaxRows {
		return nil, false
	}
	if sc == nil {
		sc = &Scratch{}
	}
	return tryEncodeFSST(dst, rows, &sc.fsst)
}

// EncodeOffsets encodes 16-row offset checkpoints and per-row lengths for rows.
func EncodeOffsets(dst []byte, rows [][]byte) []byte {
	return encodeRawOffsets(dst, rows)
}

// EncodeOffsetsFromLens encodes 16-row offset checkpoints and per-row lengths
// from precomputed row lengths.
func EncodeOffsetsFromLens(dst []byte, lens []int) []byte {
	return encodeRawOffsetsFromLens(dst, lens)
}

// ParseOffsets parses a 16-row checkpointed offset directory for rows from src,
// returning the index and the remaining payload bytes.
func ParseOffsets(src []byte, rows int) (OffsetIndex, []byte, error) {
	return parseRawOffsets(src, rows)
}

// NewOffsetIndex wraps raw checkpointed offset metadata into an OffsetIndex.
func NewOffsetIndex(lenWidth uint8, rows int, bases, lens []byte) OffsetIndex {
	return rawOffsetIndex{lenWidth: lenWidth, rows: rows, bases: bases, lens: lens}
}

// LenWidth returns the byte width (1, 2, or 4) used per row length entry.
func (idx OffsetIndex) LenWidth() uint8 { return idx.lenWidth }

// Rows returns the number of rows indexed.
func (idx OffsetIndex) Rows() int { return idx.rows }

// Bases returns the read-only checkpoint base slice (ceil(rows/16) * 4 bytes).
func (idx OffsetIndex) Bases() []byte { return idx.bases }

// Lens returns the read-only per-row length slice (rows * LenWidth bytes).
func (idx OffsetIndex) Lens() []byte { return idx.lens }

// RowLen returns the stored byte length of row r. Caller must ensure 0 <= r < idx.Rows().
func (idx OffsetIndex) RowLen(r int) int {
	switch idx.lenWidth {
	case 1:
		return int(idx.lens[r])
	case 2:
		return int(binary.LittleEndian.Uint16(idx.lens[r*2:]))
	case 4:
		return int(binary.LittleEndian.Uint32(idx.lens[r*4:]))
	default:
		return 0
	}
}

// RowBounds returns the [start, end) byte span of row r without checking dataLen.
func (idx OffsetIndex) RowBounds(r int) (int, int, bool) {
	if r < 0 || r >= idx.rows || (idx.lenWidth != 1 && idx.lenWidth != 2 && idx.lenWidth != 4) {
		return 0, 0, false
	}
	block := r / structuralOffsetBlockRows
	if block*4+4 > len(idx.bases) {
		return 0, 0, false
	}
	start := int(binary.LittleEndian.Uint32(idx.bases[block*4:]))
	firstRow := block * structuralOffsetBlockRows
	for i := firstRow; i < r; i++ {
		start += idx.RowLen(i)
	}
	end := start + idx.RowLen(r)
	if start < 0 || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// RowSpan returns the validated [start, end) byte span of row within dataLen.
func (idx OffsetIndex) RowSpan(row, dataLen int) (int, int, error) {
	if row < 0 || row >= idx.rows {
		return 0, 0, ErrStructuralRowOutOfRange
	}
	return idx.rowSpan(row, dataLen)
}

// TotalBytes returns the total payload byte length implied by the last block
// checkpoint and trailing row lengths.
func (idx OffsetIndex) TotalBytes() (int, bool) {
	if idx.rows == 0 {
		return 0, true
	}
	if idx.lenWidth != 1 && idx.lenWidth != 2 && idx.lenWidth != 4 {
		return 0, false
	}
	lastBlock := (idx.rows - 1) / structuralOffsetBlockRows
	if lastBlock*4+4 > len(idx.bases) {
		return 0, false
	}
	total := int(binary.LittleEndian.Uint32(idx.bases[lastBlock*4:]))
	firstRow := lastBlock * structuralOffsetBlockRows
	for r := firstRow; r < idx.rows; r++ {
		total += idx.RowLen(r)
	}
	return total, total >= 0
}

// Validate verifies all checkpoint bases and ensures row lengths sum to dataLen.
func (idx OffsetIndex) Validate(dataLen int) error {
	return idx.validate(dataLen)
}

// ValidateFSST verifies the offset directory and ensures every FSST code and
// escape sequence is valid within its row.
func (idx OffsetIndex) ValidateFSST(data []byte, symCnt int) error {
	return idx.validateFSST(data, symCnt)
}

// Reset clears the encoder symbol table in O(active symbols).
func (t *Table) Reset() { t.reset() }

// Count returns the number of active symbols in the table (0..MaxSymbols).
func (t *Table) Count() int { return t.count }

// Len returns the byte length of symbol code.
func (t *Table) Len(code int) uint8 { return t.lens[code] }

// Val returns the little-endian padded value of symbol code.
func (t *Table) Val(code int) uint64 { return t.vals[code] }

// HeaderBytes returns the serialized byte size of the table header
// (1 + count + sum(lens)).
func (t *Table) HeaderBytes() int { return t.headerBytes() }

// Add inserts a symbol of length symLen (1..MaxSymLen) into the table.
func (t *Table) Add(val uint64, symLen uint8) bool {
	return t.add(fsstSymbol{val: val, len: symLen})
}

// Contains reports whether the table already contains the given symbol.
func (t *Table) Contains(val uint64, symLen uint8) bool {
	if symLen == 0 || symLen > fsstMaxSymLen {
		return false
	}
	return t.contains(fsstSymbol{val: val, len: symLen})
}

// ParseFromBody loads a non-empty symbol table from a VS v1 FSST frame.
func (t *Table) ParseFromBody(src []byte) bool {
	return t.parseFromBody(src)
}

// FindLongest returns (code, consumedLen) for the longest matching symbol at
// src[0:], or (EscapeCode, 1) if no symbol matches.
func (t *Table) FindLongest(src []byte) (uint8, int) {
	return t.findLongest(src)
}

// EncodeRow appends the FSST-encoded representation of src to dst.
func (t *Table) EncodeRow(dst, src []byte) []byte {
	return t.encodeRow(dst, src)
}

// AppendCanonicalHeader appends the canonical serialized symbol table
// (count | lens[count] | symbol bytes) to dst.
func (t *Table) AppendCanonicalHeader(dst []byte) []byte {
	dst = append(dst, uint8(t.count))
	for i := range t.count {
		dst = append(dst, t.lens[i])
	}
	for i := range t.count {
		v := t.vals[i]
		l := int(t.lens[i])
		for b := range l {
			dst = append(dst, byte(v>>(uint(b)*8)))
		}
	}
	return dst
}

// Reset clears decoder metadata and slice references without wiping the
// 2.3 KiB symbol arrays (ParseMode/ParseTable overwrite active entries and
// clear unused tails).
func (d *Decoder) Reset() {
	if d == nil {
		return
	}
	d.symCnt = 0
	d.offsets = OffsetIndex{}
	d.data = nil
}

// SymCount returns the number of parsed symbols.
func (d *Decoder) SymCount() int { return d.symCnt }

// Syms returns a read-only pointer to the 256-entry little-endian symbol table.
func (d *Decoder) Syms() *[256]uint64 { return &d.syms }

// Lens returns a read-only pointer to the 256-entry symbol byte-length table.
func (d *Decoder) Lens() *[256]uint8 { return &d.lens }

// Offsets returns the parsed row offset index (empty for standalone tables).
func (d *Decoder) Offsets() OffsetIndex { return d.offsets }

// Data returns the compressed row payload bytes (nil for standalone tables).
func (d *Decoder) Data() []byte { return d.data }

// DecodedLen returns the exact decoded byte length of one compressed row.
func (d *Decoder) DecodedLen(src []byte) int { return d.decodedLen(src) }

// Decode appends one compressed row's exact decoded bytes to dst.
func (d *Decoder) Decode(dst, src []byte) []byte { return d.decode(dst, src) }

// ParseMode parses an FSST VS v1 body (symbol table, offset index, and code
// payload) into d. When validate is true, offset checkpoints, codes, and
// escapes are strictly verified.
func (d *Decoder) ParseMode(body []byte, rows int, validate bool) error {
	if d == nil {
		return ErrStructuralCorrupt
	}
	return d.parseMode(body, rows, validate)
}

// ParseTable parses a standalone canonical non-empty FSST symbol table
// (count | lens[count] | symbol bytes) into d and optionally populates enc.
func (d *Decoder) ParseTable(raw []byte, enc *Table) error {
	if d == nil || len(raw) <= 1 || fsstSymbolHeaderSize(raw) != len(raw) {
		return ErrStructuralCorrupt
	}
	symCnt := int(raw[0])
	lens := raw[1 : 1+symCnt]
	body := raw[1+symCnt:]
	d.symCnt = symCnt
	d.offsets = OffsetIndex{}
	d.data = nil
	if enc != nil {
		enc.reset()
	}
	for i, size := range lens {
		d.lens[i] = size
		l := int(size)
		var v uint64
		if len(body) >= 8 {
			v = binary.LittleEndian.Uint64(body) & fsstMasks[l]
		} else {
			v = loadUpTo8(body[:l])
		}
		d.syms[i] = v
		if enc != nil {
			if !enc.add(fsstSymbol{val: v, len: size}) {
				return ErrStructuralCorrupt
			}
		}
		body = body[l:]
	}
	clear(d.syms[symCnt:])
	clear(d.lens[symCnt:])
	return nil
}

// DecodeAll sequentially decodes every row into dst in O(rows) time (avoiding
// per-row checkpoint rescans) and records cumulative end offsets into ends.
func (d *Decoder) DecodeAll(dst []byte, ends []uint32) ([]byte, []uint32, bool) {
	if d == nil {
		return dst[:0], ends[:0], false
	}
	idx := d.offsets
	raw := d.data
	n := idx.rows
	if cap(ends) < n {
		ends = make([]uint32, n)
	} else {
		ends = ends[:n]
	}
	dst = dst[:0]
	if n == 0 {
		return dst, ends, true
	}
	if idx.lenWidth != 1 && idx.lenWidth != 2 && idx.lenWidth != 4 {
		return dst[:0], ends[:0], false
	}
	blocks := (n + structuralOffsetBlockRows - 1) / structuralOffsetBlockRows
	if blocks*4 > len(idx.bases) || n*int(idx.lenWidth) > len(idx.lens) {
		return dst[:0], ends[:0], false
	}
	if cap(dst) < len(raw)*3+64 {
		dst = make([]byte, 0, len(raw)*3+64)
	}
	off := 0
	switch idx.lenWidth {
	case 1:
		for i := range n {
			if i%structuralOffsetBlockRows == 0 {
				off = int(binary.LittleEndian.Uint32(idx.bases[(i/structuralOffsetBlockRows)*4:]))
			}
			l := int(idx.lens[i])
			if off < 0 || l > len(raw)-off {
				return dst[:0], ends[:0], false
			}
			dst = d.decode(dst, raw[off:off+l])
			ends[i] = uint32(len(dst))
			off += l
		}
	case 2:
		for i := range n {
			if i%structuralOffsetBlockRows == 0 {
				off = int(binary.LittleEndian.Uint32(idx.bases[(i/structuralOffsetBlockRows)*4:]))
			}
			l := int(binary.LittleEndian.Uint16(idx.lens[i*2:]))
			if off < 0 || l > len(raw)-off {
				return dst[:0], ends[:0], false
			}
			dst = d.decode(dst, raw[off:off+l])
			ends[i] = uint32(len(dst))
			off += l
		}
	case 4:
		for i := range n {
			if i%structuralOffsetBlockRows == 0 {
				off = int(binary.LittleEndian.Uint32(idx.bases[(i/structuralOffsetBlockRows)*4:]))
			}
			l := int(binary.LittleEndian.Uint32(idx.lens[i*4:]))
			if off < 0 || l > len(raw)-off {
				return dst[:0], ends[:0], false
			}
			dst = d.decode(dst, raw[off:off+l])
			ends[i] = uint32(len(dst))
			off += l
		}
	}
	return dst, ends, true
}

// DecodeAll sequentially decodes every row of a StructuralFSST or StructuralRaw
// column into dst and writes cumulative end offsets into ends.
func (c *Column) DecodeAll(dst []byte, ends []uint32) ([]byte, []uint32, bool) {
	if c == nil {
		return dst[:0], ends[:0], false
	}
	switch c.kind {
	case StructuralFSST:
		return c.fsst.DecodeAll(dst, ends)
	case StructuralRaw:
		n := c.rows
		if cap(ends) < n {
			ends = make([]uint32, n)
		} else {
			ends = ends[:n]
		}
		dst = dst[:0]
		for i := range n {
			s, e, err := c.rawOff.rowSpan(i, len(c.rawData))
			if err != nil {
				return dst[:0], ends[:0], false
			}
			dst = append(dst, c.rawData[s:e]...)
			ends[i] = uint32(len(dst))
		}
		return dst, ends, true
	default:
		return dst[:0], ends[:0], false
	}
}

// SymCount returns the number of symbols in the cached decoder.
func (d *CachedDecoder) SymCount() int { return int(d.symCnt) }

// Syms returns a read-only pointer to the 256-entry little-endian symbol table.
func (d *CachedDecoder) Syms() *[256]uint64 { return &d.syms }

// Lens returns a read-only pointer to the 256-entry symbol byte-length table.
func (d *CachedDecoder) Lens() *[256]uint8 { return &d.lens }

// ParseDecoderHeader validates the FSST symbol header and offset index in body
// without populating symbol lookup arrays.
func ParseDecoderHeader(body []byte, rowCount int) (symHdr, lens []byte, symCnt int, offsets OffsetIndex, data []byte, handled bool, err error) {
	return parseFSSTDecoderHeader(body, rowCount)
}

// LookupOrCacheDecoderInto resolves the parsed FSST symbol table for body using
// a 2-hit lock-free cache, falling back to caller-owned dst on first sight to
// avoid heap allocations on one-hit sequential scans.
func LookupOrCacheDecoderInto(body []byte, rowCount int, dst *CachedDecoder) (dec *CachedDecoder, offsets OffsetIndex, data []byte, handled bool, err error) {
	return lookupOrCacheFSSTDecoderInto(body, rowCount, dst)
}

// SetHintBody sets a borrowed VS v1 FSST frame prefix to reuse as a symbol
// table hint on subsequent EncodeInto/EncodeBoundedInto calls. Pass nil to clear.
func (s *Scratch) SetHintBody(hint []byte) {
	if s == nil {
		return
	}
	s.fsst.hintBody = hint
}

// ClearBorrowed drops borrowed input references held inside s while retaining
// owned buffer capacities for zero-allocation reuse.
func (s *Scratch) ClearBorrowed() {
	if s == nil {
		return
	}
	clear(s.fsst.sample[:cap(s.fsst.sample)])
	s.fsst.sample = s.fsst.sample[:0]
	s.fsst.hintBody = nil
}

// RetainedBytes returns the approximate capacity held by owned scratch slices
// so callers can enforce pool retention budgets. Returns 0 if s is nil.
func (s *Scratch) RetainedBytes() int {
	if s == nil {
		return 0
	}
	return 24*cap(s.fsst.sample) + cap(s.fsst.compBuf) + 8*cap(s.fsst.compLens)
}

// Table returns a pointer to the reusable encoder symbol table slot owned by s
// (used by ParseFromBody; TrainTable returns the winning trained table pointer
// directly, which alternates between s's two internal tables).
func (s *Scratch) Table() *Table {
	return &s.fsst.table
}

// TrainTable samples rows and trains s's reusable FSST symbol table with zero
// heap allocations when warm.
func (s *Scratch) TrainTable(rows [][]byte) *Table {
	sample := buildFSSTSampleInto(s.fsst.sample[:0], rows)
	s.fsst.sample = sample
	return trainFSSTInto(sample, &s.fsst)
}

// CompBuf returns s's reusable compressed-bytes scratch slice reset to length 0.
func (s *Scratch) CompBuf() []byte {
	return s.fsst.compBuf[:0]
}

// SetCompBuf saves a grown compressed-bytes scratch slice back into s for reuse.
func (s *Scratch) SetCompBuf(buf []byte) {
	s.fsst.compBuf = buf
}

// GrowCompLens ensures s's reusable compressed-length scratch slice has length n
// and returns it.
func (s *Scratch) GrowCompLens(n int) []int {
	s.fsst.compLens = slices.Grow(s.fsst.compLens[:0], n)[:n]
	return s.fsst.compLens
}
