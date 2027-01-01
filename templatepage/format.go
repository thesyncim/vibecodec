package templatepage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
)

const (
	// Magic is the 4-byte VTP1 page magic.
	Magic = "VTP1"
	// FormatVersion is the current VTP1 wire format version.
	FormatVersion uint8 = 1

	// HeaderSize is the fixed byte length of the VTP1 page header.
	HeaderSize = 24
	// TemplateEntrySize is the fixed header size per template descriptor.
	TemplateEntrySize = 8
	// PartDescSize is the fixed byte length of each part descriptor.
	PartDescSize = 20

	// MaxTemplates is the maximum number of templates per page (4-bit IDs).
	MaxTemplates = 16
	// MaxParts is the maximum number of variable parts per template.
	MaxParts = 32
	// MaxPageRows is the maximum number of rows supported in a single VTP1 page.
	MaxPageRows = 65536
	// MaxPageBytes is the fail-closed upper bound on an encoded page size.
	MaxPageBytes = 16 << 20 // 16 MiB
	// MaxDictEntries is the maximum cardinality of a PartDict slot.
	MaxDictEntries = 2048
	// MaxDictBytes is the maximum concatenated byte length of a PartDict slot.
	MaxDictBytes = 65535
	// MaxLiteralLen is the maximum length of a single static literal fragment.
	MaxLiteralLen = 65535
	// MaxDigitWidth is the maximum fixed decimal width of a PartUint slot.
	MaxDigitWidth = 20

	// Header flag bits.
	flagHasNulls uint8 = 1 << 0

	// Part flag bits.
	partFlagUpperHex uint8 = 1 << 0

	// DefaultProbeRows is the number of non-null rows inspected before bailing
	// out on unstructured free text.
	DefaultProbeRows = 24
)

// PartKind identifies the physical encoding of a variable template slot.
type PartKind uint8

const (
	// PartUint stores unsigned base-10 integers bit-packed relative to a base
	// value. When Param > 0, values are formatted zero-padded to exact width
	// Param; when Param == 0, canonical decimal representation (no leading zeros
	// except "0") is used.
	PartUint PartKind = 1
	// PartInt stores signed canonical base-10 int64 values bit-packed as
	// uint64(val) - uint64(base).
	PartInt PartKind = 2
	// PartDict stores distinct byte slices in strictly sorted lexicographical
	// order with bit-packed bp128 codes.
	PartDict PartKind = 3
	// PartHex stores fixed-length uniform-case ASCII hexadecimal strings packed
	// two nibbles per byte (4 bits per hex character).
	PartHex PartKind = 4
	// PartRaw stores inline raw byte slices, either fixed-length (Param > 0,
	// no offset table) or variable-length (Param == 0, uint32 offset table).
	PartRaw PartKind = 5
)

// String returns the human-readable name of k.
func (k PartKind) String() string {
	switch k {
	case PartUint:
		return "uint"
	case PartInt:
		return "int"
	case PartDict:
		return "dict"
	case PartHex:
		return "hex"
	case PartRaw:
		return "raw"
	default:
		return "unknown"
	}
}

var (
	// ErrCorrupt is returned when a VTP1 page fails any structural, CRC,
	// padding, overflow, sorting, or canonical-split validation check.
	ErrCorrupt = errors.New("templatepage: corrupt or malformed page")
	// ErrBounds is returned when an offset, row index, or buffer size is out of range.
	ErrBounds = errors.New("templatepage: bounds exceeded")
	// ErrNoTemplate is returned when EncodeIfSmaller/Encode cannot build a
	// pattern-template page smaller than the competing baseline.
	ErrNoTemplate = errors.New("templatepage: input not suitable or not smaller than baseline")
	// ErrInvalidPredicate is returned when a Predicate has an unknown operator or invalid child.
	ErrInvalidPredicate = errors.New("templatepage: invalid predicate")
	// ErrInvalidUpdate is returned when a RowUpdate contains an invalid or duplicate row index.
	ErrInvalidUpdate = errors.New("templatepage: invalid update")
)

// Options configures VTP1 encoding and size-gating behavior.
type Options struct {
	// BaselineBytes is the byte size of the best competing encoding. If > 0,
	// Encode strictly rejects pages whose encoded size is >= BaselineBytes.
	// It is also recorded in the header for the 75%-savings re-encode signal.
	// If 0, raw input size (sum of byte lengths + 4*(n+1) offsets + null bitmap)
	// is used as the baseline.
	BaselineBytes int
	// StreamSlackBytes optionally reserves extra zeroed capacity bytes at the
	// end of each mutable variable part stream (PartDict/PartRaw/PartUint/PartInt)
	// to absorb small in-place updates without shifting neighboring streams.
	// Note that slack bytes count toward the encoded page size and the size gate.
	StreamSlackBytes int
}

// PartDesc describes a validated variable part stream inside a Page.
type PartDesc struct {
	Kind      PartKind
	Flags     uint8
	Param     uint16 // digitWidth (PartUint), hexLen (PartHex), fixedLen (PartRaw)
	BitWidth  uint8  // delta width (PartUint/PartInt) or dict code width (PartDict)
	StreamOff uint32 // absolute byte offset within Page.raw
	StreamLen uint32 // active encoded byte length
	StreamCap uint32 // allocated byte capacity (>= StreamLen; trailing bytes zero)

	// Parsed metadata populated during Open (zero heap allocations).
	base        uint64 // min value (PartUint) or uint64(min) (PartInt)
	dictCount   uint16 // number of dictionary entries (PartDict)
	dictLenOff  uint32 // offset to lengths table within stream (2)
	dictDataOff uint32 // offset to concatenated entry bytes
	dictDataLen uint32 // total byte length of concatenated dict entries
	dictCodeOff uint32 // offset to packed bp128 codes
	rawDataOff  uint32 // offset to raw payload (variable PartRaw)
}

// UpperHex reports whether a PartHex slot uses uppercase 'A'-'F' digits.
func (d *PartDesc) UpperHex() bool {
	return d.Flags&partFlagUpperHex != 0
}

// Template describes one validated pattern template inside a Page.
type Template struct {
	RowCount int
	NumParts int
	// Literals contains NumParts+1 slices pointing directly into Page.raw.
	Literals [][]byte
	// Parts contains NumParts descriptors.
	Parts []PartDesc
}

// templateMeta stores compact byte offsets into Page.raw so Page stays ~450 B
// (instead of embedding 40+ KiB of inline literal/part arrays) and OpenInto
// allocates zero heap memory.
type templateMeta struct {
	rowCount   int32
	numParts   uint8
	dirOff     uint32 // offset of TemplateEntry in Page.raw
	litDataOff uint32 // offset of concatenated literal bytes in Page.raw
	partsOff   uint32 // offset of PartDesc wire array in Page.raw
}

// Page is a validated, zero-copy view over an encoded VTP1 byte slice.
type Page struct {
	raw          []byte
	flags        uint8
	numTemplates uint8
	idBitWidth   uint8
	rowCount     int
	nonNullCount int
	nullCount    int
	origBaseline uint32
	initEncoded  uint32
	nullBitmap   []byte
	idStream     []byte
	streamsStart uint32
	tplMeta      [MaxTemplates]templateMeta
}

// BitsetWords returns the number of uint64 words required to hold n row bits.
func BitsetWords(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + 63) >> 6
}

// Bytes returns the underlying immutable VTP1 wire bytes.
func (p *Page) Bytes() []byte { return p.raw }

// RowCount returns the total number of rows (including NULLs).
func (p *Page) RowCount() int { return p.rowCount }

// NonNullCount returns the number of non-null rows.
func (p *Page) NonNullCount() int { return p.nonNullCount }

// NullCount returns the number of NULL rows.
func (p *Page) NullCount() int { return p.nullCount }

// TemplateCount returns the number of templates in the page (1..16).
func (p *Page) TemplateCount() int { return int(p.numTemplates) }

// IDBitWidth returns the bit width of template IDs (0 when TemplateCount == 1, 1..4 otherwise).
func (p *Page) IDBitWidth() int { return int(p.idBitWidth) }

// OrigBaselineBytes returns the baseline byte size recorded at page creation.
func (p *Page) OrigBaselineBytes() int { return int(p.origBaseline) }

// InitEncodedBytes returns the initial encoded byte size recorded at page creation.
func (p *Page) InitEncodedBytes() int { return int(p.initEncoded) }

// SavingsBytes returns origBaseline - initEncoded (may be <= 0 if unrecorded).
func (p *Page) SavingsBytes() int64 {
	return int64(p.origBaseline) - int64(p.initEncoded)
}

// GrowthBytes returns len(raw) - initEncoded.
func (p *Page) GrowthBytes() int64 {
	return int64(len(p.raw)) - int64(p.initEncoded)
}

// NeedsReencode reports whether cumulative growth has exceeded 75% (three
// quarters) of the format's original savings relative to OrigBaselineBytes.
func (p *Page) NeedsReencode() bool {
	return needsReencode(int64(p.origBaseline), int64(p.initEncoded), int64(len(p.raw)))
}

func needsReencode(baseline, initEncoded, curLen int64) bool {
	growth := curLen - initEncoded
	if growth <= 0 {
		return false
	}
	saved := baseline - initEncoded
	if saved <= 0 {
		return true
	}
	// growth / saved > 3 / 4  <==>  growth * 4 > saved * 3
	return growth*4 > saved*3
}

func (p *Page) readPartDesc(off uint32, rows int) PartDesc {
	b := p.raw[off : off+PartDescSize]
	pd := PartDesc{
		Kind:      PartKind(b[0]),
		Flags:     b[1],
		Param:     binary.LittleEndian.Uint16(b[2:4]),
		BitWidth:  b[4],
		StreamOff: binary.LittleEndian.Uint32(b[8:12]),
		StreamLen: binary.LittleEndian.Uint32(b[12:16]),
		StreamCap: binary.LittleEndian.Uint32(b[16:20]),
	}
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint, PartInt:
		pd.base = binary.LittleEndian.Uint64(stream[:8])
	case PartDict:
		dc := int(binary.LittleEndian.Uint16(stream[:2]))
		lenTableEnd := 2 + dc*2
		var dataLen uint32
		for d := range dc {
			dataLen += uint32(binary.LittleEndian.Uint16(stream[2+d*2 : 4+d*2]))
		}
		pd.dictCount = uint16(dc)
		pd.dictLenOff = 2
		pd.dictDataOff = uint32(lenTableEnd)
		pd.dictDataLen = dataLen
		pd.dictCodeOff = uint32(lenTableEnd) + dataLen
	case PartRaw:
		if pd.Param == 0 {
			pd.rawDataOff = uint32(rows+1) * 4
		}
	}
	return pd
}

func (p *Page) readTemplate(i int, litOut *[MaxParts + 1][]byte, partOut *[MaxParts]PartDesc) Template {
	m := &p.tplMeta[i]
	numParts := int(m.numParts)
	numLits := numParts + 1
	lenOff := int(m.dirOff) + TemplateEntrySize
	cur := int(m.litDataOff)
	for l := range numLits {
		ll := int(binary.LittleEndian.Uint16(p.raw[lenOff+l*2 : lenOff+l*2+2]))
		litOut[l] = p.raw[cur : cur+ll]
		cur += ll
	}
	pOff := m.partsOff
	for pi := range numParts {
		partOut[pi] = p.readPartDesc(pOff, int(m.rowCount))
		pOff += PartDescSize
	}
	return Template{
		RowCount: int(m.rowCount),
		NumParts: numParts,
		Literals: litOut[:numLits],
		Parts:    partOut[:numParts],
	}
}

// TemplateInto populates dst with the i-th template descriptor
// (0 <= i < TemplateCount()), reusing dst.Literals and dst.Parts backing arrays
// so warm calls allocate 0 B/op. Returns false if p or dst is nil or i is out
// of range.
func (p *Page) TemplateInto(i int, dst *Template) bool {
	if p == nil || dst == nil || i < 0 || i >= int(p.numTemplates) {
		return false
	}
	m := &p.tplMeta[i]
	numParts := int(m.numParts)
	numLits := numParts + 1
	lits := dst.Literals
	if cap(lits) < numLits {
		lits = make([][]byte, numLits)
	} else {
		lits = lits[:numLits]
	}
	parts := dst.Parts
	if cap(parts) < numParts {
		parts = make([]PartDesc, numParts)
	} else {
		parts = parts[:numParts]
	}
	lenOff := int(m.dirOff) + TemplateEntrySize
	cur := int(m.litDataOff)
	for l := range numLits {
		ll := int(binary.LittleEndian.Uint16(p.raw[lenOff+l*2 : lenOff+l*2+2]))
		lits[l] = p.raw[cur : cur+ll]
		cur += ll
	}
	pOff := m.partsOff
	for pi := range numParts {
		parts[pi] = p.readPartDesc(pOff, int(m.rowCount))
		pOff += PartDescSize
	}
	dst.RowCount = int(m.rowCount)
	dst.NumParts = numParts
	dst.Literals = lits
	dst.Parts = parts
	return true
}

// TemplateAt returns the i-th template descriptor (0 <= i < TemplateCount()).
func (p *Page) TemplateAt(i int) *Template {
	var tpl Template
	if !p.TemplateInto(i, &tpl) {
		panic("templatepage: template index out of range")
	}
	return &tpl
}

// IsNull reports whether row is NULL. Caller must pass 0 <= row < RowCount().
func (p *Page) IsNull(row int) bool {
	if len(p.nullBitmap) == 0 {
		return false
	}
	return (p.nullBitmap[row>>3]>>(uint(row)&7))&1 != 0
}

// power-of-10 lookup table for 0..19 (10^20 overflows uint64).
var pow10 = [20]uint64{
	1,
	10,
	100,
	1000,
	10000,
	100000,
	1000000,
	10000000,
	100000000,
	1000000000,
	10000000000,
	100000000000,
	1000000000000,
	10000000000000,
	100000000000000,
	1000000000000000,
	10000000000000000,
	100000000000000000,
	1000000000000000000,
	10000000000000000000,
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func isLowerHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

func isUpperHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'F')
}

func hexNibble(b byte, upper bool) (uint8, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case !upper && b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case upper && b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

const (
	hexDigitsLower = "0123456789abcdef"
	hexDigitsUpper = "0123456789ABCDEF"
)

// parseUintFixed parses an exact digitWidth-byte zero-padded decimal uint64.
func parseUintFixed(b []byte, digitWidth int) (uint64, bool) {
	if len(b) != digitWidth || digitWidth <= 0 || digitWidth > MaxDigitWidth {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// parseUintCanonical parses a canonical non-negative base-10 uint64
// (no leading zeros except "0").
func parseUintCanonical(b []byte) (uint64, bool) {
	if len(b) == 0 || len(b) > MaxDigitWidth {
		return 0, false
	}
	if len(b) > 1 && b[0] == '0' {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// parseIntCanonical parses a canonical signed base-10 int64
// (no "-0", no leading zeros after optional '-').
func parseIntCanonical(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	s := b
	if s[0] == '-' {
		neg = true
		s = s[1:]
		if len(s) == 0 || s[0] == '0' {
			return 0, false
		}
	}
	u, ok := parseUintCanonical(s)
	if !ok {
		return 0, false
	}
	if neg {
		if u > uint64(math.MaxInt64)+1 {
			return 0, false
		}
		if u == uint64(math.MaxInt64)+1 {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	if u > uint64(math.MaxInt64) {
		return 0, false
	}
	return int64(u), true
}

// uintDecimalLen returns the number of decimal digits in v (1..20).
func uintDecimalLen(v uint64) int {
	for i := 1; i < len(pow10); i++ {
		if v < pow10[i] {
			return i
		}
	}
	return 20
}

// appendUintFixed appends v zero-padded to exact width digitWidth.
func appendUintFixed(dst []byte, v uint64, digitWidth int) []byte {
	var buf [MaxDigitWidth]byte
	for i := digitWidth - 1; i >= 0; i-- {
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[:digitWidth]...)
}

// appendUintCanonical appends v in canonical base-10 with no leading zeros.
func appendUintCanonical(dst []byte, v uint64) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	var buf [MaxDigitWidth]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[i:]...)
}

// appendIntCanonical appends v in canonical signed base-10.
func appendIntCanonical(dst []byte, v int64) []byte {
	if v < 0 {
		dst = append(dst, '-')
		// Handle MinInt64 without overflow.
		return appendUintCanonical(dst, uint64(^v)+1)
	}
	return appendUintCanonical(dst, uint64(v))
}

// packedBytes64 returns the number of bytes needed to pack n uint64 values at
// bw bits per value (0 <= bw <= 64). Uses uint64 math to avoid overflow.
func packedBytes64(n int, bw uint8) uint64 {
	if n <= 0 || bw == 0 {
		return 0
	}
	totalBits := uint64(n) * uint64(bw)
	return (totalBits + 7) >> 3
}

// bitWidth64 returns the minimum number of bits needed to represent v (0..64).
func bitWidth64(v uint64) uint8 {
	return uint8(bits.Len64(v))
}

// packUint64 writes vals packed LSB-first at bw bits each into dst.
// Caller ensures len(dst) >= packedBytes64(len(vals), bw) and all vals < 1<<bw.
func packUint64(dst []byte, vals []uint64, bw uint8) {
	if len(vals) == 0 || bw == 0 {
		return
	}
	need := int(packedBytes64(len(vals), bw))
	if bw == 8 {
		for i, v := range vals {
			dst[i] = byte(v)
		}
		return
	}
	if bw == 16 {
		for i, v := range vals {
			binary.LittleEndian.PutUint16(dst[i*2:], uint16(v))
		}
		return
	}
	if bw == 32 {
		for i, v := range vals {
			binary.LittleEndian.PutUint32(dst[i*4:], uint32(v))
		}
		return
	}
	if bw == 64 {
		for i, v := range vals {
			binary.LittleEndian.PutUint64(dst[i*8:], v)
		}
		return
	}
	clear(dst[:need])
	var acc uint64
	var accBits uint
	pos := 0
	ubw := uint(bw)
	for _, v := range vals {
		acc |= v << accBits
		accBits += ubw
		for accBits >= 8 {
			dst[pos] = byte(acc)
			pos++
			acc >>= 8
			accBits -= 8
		}
	}
	if accBits > 0 {
		dst[pos] = byte(acc)
	}
}

// packUint64Safe handles all bit widths 0..64 cleanly including 57..63 bits
// where a value straddling a byte boundary can exceed a single 64-bit register.
func packUint64Safe(dst []byte, vals []uint64, bw uint8) {
	if len(vals) == 0 || bw == 0 {
		return
	}
	if bw <= 56 || bw == 64 {
		packUint64(dst, vals, bw)
		return
	}
	need := int(packedBytes64(len(vals), bw))
	clear(dst[:need])
	var bitPos uint64
	ubw := uint(bw)
	for _, v := range vals {
		rem := ubw
		val := v
		for rem > 0 {
			byteIdx := int(bitPos >> 3)
			bitOff := uint(bitPos & 7)
			take := 8 - bitOff
			if take > rem {
				take = rem
			}
			mask := uint64((1 << take) - 1)
			dst[byteIdx] |= byte((val & mask) << bitOff)
			val >>= take
			rem -= take
			bitPos += uint64(take)
		}
	}
}

// unpackUint64At reads the idx-th LSB-first bw-bit value from src (0 <= bw <= 64).
func unpackUint64At(src []byte, idx int, bw uint8) uint64 {
	switch bw {
	case 0:
		return 0
	case 8:
		return uint64(src[idx])
	case 16:
		return uint64(binary.LittleEndian.Uint16(src[idx*2:]))
	case 32:
		return uint64(binary.LittleEndian.Uint32(src[idx*4:]))
	case 64:
		return binary.LittleEndian.Uint64(src[idx*8:])
	}
	bitOff := uint64(idx) * uint64(bw)
	byteIdx := int(bitOff >> 3)
	bitPos := uint(bitOff & 7)
	ubw := uint(bw)
	var mask uint64 = (uint64(1) << ubw) - 1
	if bitPos+ubw <= 64 && byteIdx+8 <= len(src) {
		return (binary.LittleEndian.Uint64(src[byteIdx:]) >> bitPos) & mask
	}
	var val uint64
	var got uint
	for got < ubw {
		take := 8 - bitPos
		if take > ubw-got {
			take = ubw - got
		}
		chunk := uint64(src[byteIdx]>>bitPos) & ((uint64(1) << take) - 1)
		val |= chunk << got
		got += take
		byteIdx++
		bitPos = 0
	}
	return val
}

// setUint64At writes val into the idx-th LSB-first bw-bit slot of dst (0 <= bw <= 64).
func setUint64At(dst []byte, idx int, bw uint8, val uint64) {
	switch bw {
	case 0:
		return
	case 8:
		dst[idx] = byte(val)
		return
	case 16:
		binary.LittleEndian.PutUint16(dst[idx*2:], uint16(val))
		return
	case 32:
		binary.LittleEndian.PutUint32(dst[idx*4:], uint32(val))
		return
	case 64:
		binary.LittleEndian.PutUint64(dst[idx*8:], val)
		return
	}
	bitOff := uint64(idx) * uint64(bw)
	byteIdx := int(bitOff >> 3)
	bitPos := uint(bitOff & 7)
	rem := uint(bw)
	v := val
	for rem > 0 {
		take := 8 - bitPos
		if take > rem {
			take = rem
		}
		mask := byte(((1 << take) - 1) << bitPos)
		dst[byteIdx] = (dst[byteIdx] &^ mask) | byte((v&uint64((1<<take)-1))<<bitPos)
		v >>= take
		rem -= take
		byteIdx++
		bitPos = 0
	}
}

// validatePackedUint64Padding ensures exact byte length and zero trailing padding bits.
func validatePackedUint64Padding(src []byte, n int, bw uint8) bool {
	if bw > 64 {
		return false
	}
	want := packedBytes64(n, bw)
	if uint64(len(src)) != want {
		return false
	}
	if n <= 0 || bw == 0 {
		return true
	}
	rem := (uint64(n) * uint64(bw)) & 7
	if rem == 0 {
		return true
	}
	mask := ^byte((1 << uint(rem)) - 1)
	return src[want-1]&mask == 0
}

// containsBoundaryCollision reports whether value causes an ambiguous greedy
// first-occurrence split when immediately followed by literal sep.
// Equivalent to bytes.Index(append(value, sep[:len(sep)-1]...), sep) >= 0,
// computed with zero allocations.
func containsBoundaryCollision(value, sep []byte) bool {
	if len(sep) == 0 {
		return true
	}
	if bytes.Contains(value, sep) {
		return true
	}
	// Check whether any proper non-empty suffix of value equals a prefix of sep.
	maxOvl := min(len(value), len(sep)-1)
	for k := 1; k <= maxOvl; k++ {
		if bytes.Equal(value[len(value)-k:], sep[:k]) {
			return true
		}
	}
	return false
}

// Split decomposes s canonically under template t into its part byte slices.
// Returns false if s does not match t or violates the unambiguous split rule.
// Caller must supply len(out) >= t.NumParts.
func (t *Template) Split(s []byte, out [][]byte) bool {
	l0 := t.Literals[0]
	if !bytes.HasPrefix(s, l0) {
		return false
	}
	lk := t.Literals[t.NumParts]
	rem := s[len(l0):]
	if !bytes.HasSuffix(rem, lk) {
		return false
	}
	if len(rem) < len(lk) {
		return false
	}
	rem = rem[:len(rem)-len(lk)]
	if t.NumParts == 0 {
		return len(rem) == 0
	}
	pos := 0
	end := len(rem)
	for i := 0; i < t.NumParts; i++ {
		pd := &t.Parts[i]
		isLast := i == t.NumParts-1
		switch pd.Kind {
		case PartUint:
			if pd.Param > 0 {
				w := int(pd.Param)
				if pos+w > end {
					return false
				}
				sv := rem[pos : pos+w]
				if _, ok := parseUintFixed(sv, w); !ok {
					return false
				}
				out[i] = sv
				pos += w
			} else {
				j := pos
				for j < end && isASCIIDigit(rem[j]) {
					j++
				}
				if j == pos {
					return false
				}
				sv := rem[pos:j]
				if _, ok := parseUintCanonical(sv); !ok {
					return false
				}
				out[i] = sv
				pos = j
			}
		case PartInt:
			j := pos
			if j < end && rem[j] == '-' {
				j++
			}
			for j < end && isASCIIDigit(rem[j]) {
				j++
			}
			sv := rem[pos:j]
			if _, ok := parseIntCanonical(sv); !ok {
				return false
			}
			out[i] = sv
			pos = j
		case PartHex:
			w := int(pd.Param)
			if pos+w > end {
				return false
			}
			sv := rem[pos : pos+w]
			upper := pd.UpperHex()
			for _, b := range sv {
				if upper {
					if !isUpperHex(b) {
						return false
					}
				} else {
					if !isLowerHex(b) {
						return false
					}
				}
			}
			out[i] = sv
			pos += w
		case PartRaw:
			if pd.Param > 0 {
				w := int(pd.Param)
				if pos+w > end {
					return false
				}
				out[i] = rem[pos : pos+w]
				pos += w
			} else if isLast {
				out[i] = rem[pos:end]
				pos = end
			} else {
				sep := t.Literals[i+1]
				if len(sep) == 0 {
					return false
				}
				idx := bytes.Index(rem[pos:end], sep)
				if idx < 0 {
					return false
				}
				sv := rem[pos : pos+idx]
				if containsBoundaryCollision(sv, sep) {
					return false
				}
				out[i] = sv
				pos += idx
			}
		case PartDict:
			if isLast {
				out[i] = rem[pos:end]
				pos = end
			} else {
				sep := t.Literals[i+1]
				if len(sep) == 0 {
					return false
				}
				idx := bytes.Index(rem[pos:end], sep)
				if idx < 0 {
					return false
				}
				sv := rem[pos : pos+idx]
				if containsBoundaryCollision(sv, sep) {
					return false
				}
				out[i] = sv
				pos += idx
			}
		default:
			return false
		}
		if !isLast {
			sep := t.Literals[i+1]
			if pos+len(sep) > end || !bytes.Equal(rem[pos:pos+len(sep)], sep) {
				return false
			}
			pos += len(sep)
		}
	}
	return pos == end
}
