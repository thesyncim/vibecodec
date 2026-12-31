package compactstream

import (
	"github.com/thesyncim/vibecodec/tabledict"
)

// RankContext supplies physical ranks when the prefix-integer planner checks
// whether a rank-affine encoding can beat a shape-local stream.
type RankContext = compactRankContext

// NewRankContext creates a RankContext backed by caller-owned storage.
func NewRankContext(shape, shapeRows int, storage []uint16) RankContext {
	return compactRankContext{
		shape:     shape,
		shapeRows: shapeRows,
		storage:   storage,
	}
}

// Resolve populates physical ranks for the shape from layout on first use.
func (c *RankContext) Resolve(layout RankLayout) { c.resolve(layout) }

// Ranks returns the resolved physical ranks, if populated.
func (c *RankContext) Ranks() []uint16 { return c.ranks }

// PrefixIntOrder compares stored values of a prefix-integer stream with a
// target value in the byte order of the spelled keys.
type PrefixIntOrder = compactPrefixIntOrder

// NewPrefixIntOrder constructs a PrefixIntOrder comparator.
func NewPrefixIntOrder(want uint64, digits int, spelled, suffixBelow bool) PrefixIntOrder {
	return compactPrefixIntOrder{
		want:        want,
		digits:      digits,
		spelled:     spelled,
		suffixBelow: suffixBelow,
	}
}

// Compare returns -1, 0, or +1 as the spelling for value sorts before, equal
// to, or after the needle.
func (o PrefixIntOrder) Compare(value uint64) int { return o.compare(value) }

// NewView constructs a zero-copy View directly from already-validated raw
// stream sections without retaining the full source slice.
func NewView(
	kind, width uint8,
	count, dictCount int,
	dictDir, dictData, data []byte,
	encoded int,
	dict *tabledict.TableDict,
) View {
	return compactStreamView{
		kind:      kind,
		width:     width,
		count:     count,
		dictCount: dictCount,
		dictDir:   dictDir,
		dictData:  dictData,
		data:      data,
		encoded:   encoded,
		dict:      dict,
	}
}

// Encoding returns a planned Encoding referencing v's already-encoded bytes.
func (v *View) Encoding() Encoding { return v.encoding() }

// NewEncoding constructs a planned Encoding from its raw sections.
func NewEncoding(kind, width uint8, count int, data []byte, dict [][]byte) Encoding {
	return compactStreamEncoding{
		kind:  kind,
		width: width,
		count: count,
		data:  data,
		dict:  dict,
	}
}

// Data returns the encoded payload section of e.
func (e Encoding) Data() []byte { return e.data }

// Dict returns the dictionary entry spellings of e.
func (e Encoding) Dict() [][]byte { return e.dict }

// Stored returns the referenced View when e aliases an already-encoded stream.
func (e Encoding) Stored() *View { return e.stored }

// --- SeqState methods ---

// AppendAlphabet renders an admitted alphabet stream at row using cursor state.
func (s *SeqState) AppendAlphabet(dst []byte, v *View, row int) ([]byte, bool) {
	return s.appendAlphabet(dst, v, row)
}

// AppendArithmeticPrefixKey renders a linear arithmetic PrefixInt stream at row.
func (s *SeqState) AppendArithmeticPrefixKey(dst []byte, v *View, row int) ([]byte, bool) {
	return s.appendArithmeticPrefixKey(dst, v, row)
}

// AppendFrontKey renders a front-coded stream at row given the previous key.
func (s *SeqState) AppendFrontKey(dst []byte, v *View, row int, previous []byte) ([]byte, bool) {
	return s.appendFrontKey(dst, v, row, previous)
}

// AppendRankAffine renders a rank-affine stream at physical rank row.
func (s *SeqState) AppendRankAffine(dst []byte, v *View, row int) ([]byte, bool) {
	return s.appendRankAffine(dst, v, row)
}

// Seek primes sequential cursor state at an arbitrary row ordinal.
func (s *SeqState) Seek(v *View, row int) { s.seek(v, row) }

// AppendValue appends the value at row using sequential cursor state s.
func (s *SeqState) AppendValue(dst []byte, v *View, row int) ([]byte, bool) {
	return s.appendValue(dst, v, row)
}

// AppendDictionary appends row from a dictionary stream using sequential cursor
// state s and precomputed entry boundary offsets bounds.
func (s *SeqState) AppendDictionary(dst []byte, v *View, row int, bounds []uint16) ([]byte, bool) {
	return s.appendDictionary(dst, v, row, bounds)
}

// SkipAlphabet advances s across an alphabet-coded row within its current
// restart block without materializing the output bytes.
func (s *SeqState) SkipAlphabet(v *View, row int) bool {
	return s.skipAlphabet(v, row)
}

// Next returns the next expected sequential row ordinal tracked by s.
func (s *SeqState) Next() int { return s.next }

// SetNext updates the next expected sequential row ordinal tracked by s.
func (s *SeqState) SetNext(next int) { s.next = next }

// Value returns the current accumulator or bit-reservoir value tracked by s.
func (s *SeqState) Value() int64 { return s.value }

// SetValue updates the current accumulator or bit-reservoir value tracked by s.
func (s *SeqState) SetValue(value int64) { s.value = value }

// Bit returns the current bit offset or available reservoir bits tracked by s.
func (s *SeqState) Bit() int { return s.bit }

// SetBit updates the current bit offset or available reservoir bits tracked by s.
func (s *SeqState) SetBit(bit int) { s.bit = bit }

// Cursor returns the current byte cursor tracked by s.
func (s *SeqState) Cursor() int { return s.cursor }

// SetCursor updates the current byte cursor tracked by s.
func (s *SeqState) SetCursor(cursor int) { s.cursor = cursor }

// PreviousLen returns the previously decoded key byte length tracked by s.
func (s *SeqState) PreviousLen() int { return int(s.previousLen) }

// CanonicalDecimalPairs holds the two-ASCII-digit lookup table "00".."99".
const CanonicalDecimalPairs = canonicalDecimalPairs

// --- Scratch encoders & dictionary planners ---

// EncodeAlphabet attempts to encode values with an alphabet stream under limit bytes.
func (s *Scratch) EncodeAlphabet(slot int, values [][]byte, limit int) (Encoding, bool) {
	return s.encodeAlphabet(slot, values, limit)
}

// EncodeDate encodes date day ordinals into scratch slot.
func (s *Scratch) EncodeDate(slot int, values []int32) Encoding {
	return s.encodeDate(slot, values)
}

// EncodeDelta encodes signed integers with restart-framed zigzag varint deltas.
func (s *Scratch) EncodeDelta(slot int, values []int64) Encoding {
	return s.encodeDelta(slot, values)
}

// EncodeDeltaPack encodes signed integers with restart-framed bit-packed zigzag deltas.
func (s *Scratch) EncodeDeltaPack(slot int, values []int64) Encoding {
	return s.encodeDeltaPack(slot, values)
}

// EncodeFOR encodes signed integers with frame-of-reference bit packing.
func (s *Scratch) EncodeFOR(slot int, values []int64) Encoding {
	return s.encodeFOR(slot, values)
}

// EncodeFront encodes sorted byte spellings with restart-framed front coding.
func (s *Scratch) EncodeFront(slot int, values [][]byte) Encoding {
	return s.encodeFront(slot, values)
}

// EncodePrefixIntShape attempts to encode a shape column as a PrefixInt stream.
func (s *Scratch) EncodePrefixIntShape(slot int, values [][]byte, ranks []uint16, leafRows int) (Encoding, bool) {
	return s.encodePrefixIntShape(slot, values, ranks, leafRows)
}

// EncodeShapeWithRankContext encodes one shape column using optional rank context.
func (s *Scratch) EncodeShapeWithRankContext(
	values [][]byte,
	ranks []uint16,
	leafRows int,
	rankContext *RankContext,
	rankView RankLayout,
) Encoding {
	return s.encodeShapeWithRankContext(values, ranks, leafRows, rankContext, rankView)
}

// FinishDictionary consumes the most recent successful dictionary measurement
// once. Pass the same unchanged values and emit the encoding before reusing s
// or releasing the input spellings. The packed IDs reuse the census storage.
func (s *Scratch) FinishDictionary(values [][]byte) Encoding {
	return s.finishDictionary(values)
}

// MeasureDictionary measures the dictionary encoding size of values into scratch slot 0.
func (s *Scratch) MeasureDictionary(values [][]byte) int {
	return s.measureDictionary(values)
}

// MeasureDictionaryWithLimit measures the dictionary encoding size, aborting past limit.
func (s *Scratch) MeasureDictionaryWithLimit(values [][]byte, limit int) int {
	return s.measureDictionaryWithLimit(values, limit)
}

// TryEncodeStructural attempts structural compression (Timestamp, UUID, IP, FSST, ALP, VRT1)
// when the complete stream is strictly smaller than limit bytes.
func (s *Scratch) TryEncodeStructural(values [][]byte, limit int) (Encoding, bool) {
	return s.tryEncodeStructural(values, limit)
}

// --- View & helper methods ---

// AlphabetBlock returns the block base length, packed length deltas, symbol bit
// offset, row count, and delta bit width for restart block.
func (v View) AlphabetBlock(block int) (base uint64, lengths []byte, packedBit, rows, width int) {
	return v.alphabetBlock(block)
}

// AlphabetParts returns the alphabet table, shared prefix, and shared suffix.
func (v View) AlphabetParts() (alphabet, prefix, suffix []byte, ok bool) {
	return v.alphabetParts()
}

// AppendPrefixInteger appends the spelled representation of value for a PrefixInt stream.
func (v *View) AppendPrefixInteger(dst []byte, value int64) ([]byte, bool) {
	return v.appendPrefixInteger(dst, value)
}

// FindPrefixInteger locates needle in a PrefixInt stream.
func (v View) FindPrefixInteger(needle []byte) (int, bool) {
	return v.findPrefixInteger(needle)
}

// CompactDecimalDigits returns the decimal digit count of value (at least 1).
func CompactDecimalDigits(value uint64) int { return compactDecimalDigits(value) }

// RankAffineShapeSpelling counts rows matching value inside shape for a RankAffine stream.
func RankAffineShapeSpelling(layout RankLayout, stream View, shape int, value []byte) int {
	return rankAffineShapeSpelling(layout, stream, shape, value)
}

// --- Primitives ---

// CompactCommonPrefix returns the shared prefix byte length of a and b.
func CompactCommonPrefix(a, b []byte) int { return compactCommonPrefix(a, b) }

// CompactPutBits writes width low bits of value into dst starting at bit offset bit.
func CompactPutBits(dst []byte, bit, width int, value uint64) {
	compactPutBits(dst, bit, width, value)
}

// CompactUvarintLen returns the unsigned varint encoded length of value.
func CompactUvarintLen(value uint64) int { return compactUvarintLen(value) }

// PutCompactUvarint writes value as an unsigned varint into dst and returns bytes written.
func PutCompactUvarint(dst []byte, value uint64) int { return putCompactUvarint(dst, value) }

// DecodePackedDeltaSteps advances value across steps bit-packed zigzag deltas.
func DecodePackedDeltaSteps(value int64, packed []byte, width, steps int) int64 {
	return decodePackedDeltaSteps(value, packed, width, steps)
}

// AppendCompactDateArithmetic appends a quoted YYYY-MM-DD date spelling using
// direct integer calendar arithmetic.
func AppendCompactDateArithmetic(dst []byte, ordinal int32) []byte {
	return appendCompactDateArithmetic(dst, ordinal)
}

// --- VCC1 helpers ---

// ValidateCrossDeltaSyntax validates framing, bounds, and exception ordering for a CrossDelta stream.
func (v View) ValidateCrossDeltaSyntax() bool { return v.validateCrossDeltaSyntax() }

// ValidateCrossFDSyntax validates framing, bounds, and exception ordering for a CrossFD stream.
func (v View) ValidateCrossFDSyntax() bool { return v.validateCrossFDSyntax() }

// DecodeStreamDictIDsInto extracts dictionary code IDs from a Dictionary encoding into dst.
func DecodeStreamDictIDsInto(dst []uint32, e Encoding) bool {
	return decodeStreamDictIDsInto(dst, e)
}

// DecodeStreamIntValuesInto extracts signed integer values from FOR/Delta/DeltaPack encodings into dst.
func DecodeStreamIntValuesInto(dst []int64, e Encoding) bool {
	return decodeStreamIntValuesInto(dst, e)
}

// --- SIMD extrema, alphabet, dictionary, and order helpers ---

// CountCompactPackedExtrema computes exact unsigned min/max over count width-bit packed values.
func CountCompactPackedExtrema(data []byte, count, width int) (minimum, maximum uint64, found, supported bool) {
	return countCompactPackedExtrema(data, count, width)
}

// ScanAlphabetSIMD decodes complete 16-symbol batches for contiguous alphabets (widths 1..6).
// On non-ARM64/non-SIMD builds it returns (0, true) so the caller runs its scalar loop.
func ScanAlphabetSIMD(dst, data []byte, bit, width, cardinality int, base byte) (int, bool) {
	return compactScanAlphabetSIMD(dst, data, bit, width, cardinality, base)
}

// SpreadAlphabet5 expands eight packed 5-bit codes into byte lanes.
func SpreadAlphabet5(packed uint64) uint64 { return compactSpreadAlphabet5(packed) }

// CountDictionaryEqual counts rows matching needle by scanning dictionary IDs.
func (v View) CountDictionaryEqual(needle []byte) (matched int, supported bool) {
	return v.countDictionaryEqual(needle)
}

// ValidUnifiedIntegerOrder reports whether op is a valid UnifiedIntegerOrder constant.
func ValidUnifiedIntegerOrder(op UnifiedIntegerOrder) bool { return validUnifiedIntegerOrder(op) }

// --- Canonical integer helpers ---

// AppendCanonicalUint6 appends the unpadded canonical decimal representation of v (for v < 1_000_000).
func AppendCanonicalUint6(dst []byte, v uint64) []byte { return appendCanonicalUint6(dst, v) }

// AppendFixedUint8 appends an 8-digit zero-padded decimal representation of v (for v < 100_000_000).
func AppendFixedUint8(dst []byte, v uint32) []byte { return appendFixedUint8(dst, v) }

// ExactDecimalInt64Value parses a canonical JSON decimal number that equals an exact int64.
func ExactDecimalInt64Value(spelling []byte) (int64, bool) {
	return exactDecimalInt64Value(spelling)
}
