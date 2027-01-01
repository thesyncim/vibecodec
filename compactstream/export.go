// Package compactstream implements the schema-free, self-delimiting columnar
// stream codec used inside VCS1 compact primary stripes.
//
// Supported reversible encodings: Dictionary, Front, FOR, Delta, Date,
// PrefixInt, DeltaPack, Alphabet, RankAffine, Structural (Timestamp, UUID, IP,
// ALP, FSST, VRT1, Template), DictFSST, and VCC1 cross-column CrossDelta and CrossFD.
//
// All hot-path scanners and decoders are zero-CGO, zero-unsafe, bounds-safe
// pure Go with optional Go 1.27 GOEXPERIMENT=simd (NEON/AVX2) kernels and
// bit-identical scalar fallbacks.
package compactstream

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/tabledict"
)

// Framing and encoding-kind constants.
const (
	// RestartRows is the bounded restart checkpoint stride for sequential codecs.
	RestartRows = compactStreamRestart
	// HeaderBytes is the fixed byte length of a compact stream header.
	HeaderBytes = compactStreamHeader

	KindDictionary uint8 = compactStreamDictionary
	KindFront      uint8 = compactStreamFront
	KindFOR        uint8 = compactStreamFOR
	KindDelta      uint8 = compactStreamDelta
	KindDate       uint8 = compactStreamDate
	KindPrefixInt  uint8 = compactStreamPrefixInt
	KindDeltaPack  uint8 = compactStreamDeltaPack
	KindAlphabet   uint8 = compactStreamAlphabet
	KindRankAffine uint8 = compactStreamRankAffine
	KindStructural uint8 = compactStreamStructural
	KindDictFSST   uint8 = compactStreamDictFSST
	KindCrossDelta uint8 = compactStreamCrossDelta
	KindCrossFD    uint8 = compactStreamCrossFD
	KindLimit      uint8 = compactStreamKindLimit

	VCCCrossDeltaHeaderBytes = vccCrossDeltaHdrBytes
	VCCCrossDeltaExcBytes    = vccCrossDeltaExcBytes
	VCCStreamFlagDate        = vccStreamFlagDate
	VCCCrossFDHeaderBytes    = vccCrossFDHdrBytes
	VCCMaxRefHoles           = vccMaxRefHoles
	VCCMinShapeRows          = vccMinShapeRows
)

// Encoding holds a planned, self-delimiting encoded stream before serialization.
type Encoding = compactStreamEncoding

// Scratch retains reusable candidate backing storage across column encodes.
type Scratch = compactStreamScratch

// View is a validated zero-copy view over an encoded compact stream.
type View = compactStreamView

// SeqState holds sequential decode/seek cursor state for bounded-restart streams.
type SeqState = compactStreamSequentialState

// VCCShapeScratch holds reusable buffers for VCC1 cross-column planning within
// a single shape.
type VCCShapeScratch = vccShapeScratch

// Bounds returns the dictionary count and successive ends of the directory,
// dictionary, and data sections. A zero total indicates truncation.
func Bounds(src []byte) (dictCount, dirEnd, dataStart, total int) {
	return compactStreamBounds(src)
}

// EncodedLen returns the serialized byte length of the stream at src.
func EncodedLen(src []byte) (int, bool) {
	return compactStreamEncodedLen(src)
}

// Open validates and opens src without a table dictionary.
func Open(src []byte) (View, error) {
	return openCompactStream(src)
}

// OpenWithDict validates and opens src against dict.
func OpenWithDict(src []byte, dict *tabledict.TableDict) (View, error) {
	return openCompactStreamWithDict(src, dict)
}

// Admitted reconstructs a stream whose grammar was already verified.
func Admitted(src []byte) (View, bool) {
	return admittedCompactStream(src)
}

// AdmittedWithDict reconstructs an already-verified stream against dict.
func AdmittedWithDict(src []byte, dict *tabledict.TableDict) (View, bool) {
	return admittedCompactStreamWithDict(src, dict)
}

// Encode chooses the smallest reversible representation for values.
func Encode(values [][]byte) Encoding {
	return encodeCompactScalarStream(values)
}

// EncodeInto encodes values using reusable scratch buffers.
func (s *Scratch) EncodeInto(values [][]byte) Encoding {
	return s.encode(values)
}

// EncodeKeysInto encodes sorted leaf key spellings using reusable scratch.
func (s *Scratch) EncodeKeysInto(values [][]byte) Encoding {
	return s.encodeKeys(values)
}

// EncodeShapeInto encodes one shape column using optional physical ranks.
func (s *Scratch) EncodeShapeInto(values [][]byte, ranks []uint16, leafRows int) Encoding {
	return s.encodeShape(values, ranks, leafRows)
}

// SetTableDict attaches an optional table dictionary for DictFSST encoding.
func (s *Scratch) SetTableDict(d *tabledict.TableDict) {
	s.tableDict = d
}

// SetFSSTHintBody attaches an optional pre-trained FSST body hint.
func (s *Scratch) SetFSSTHintBody(hint []byte) {
	s.fsstHintBody = hint
}

// SetSkipFSST disables per-leaf FSST training when true.
func (s *Scratch) SetSkipFSST(skip bool) {
	s.skipFSST = skip
}

// SetNoStructural disables structural encoders when true.
func (s *Scratch) SetNoStructural(disable bool) {
	s.noStructural = disable
}

// SetSkipHighCardDict disables full dictionary hashing on high-cardinality columns.
func (s *Scratch) SetSkipHighCardDict(skip bool) {
	s.skipHighCardDict = skip
}

// EncodedBytes returns the serialized byte size of e.
func (e Encoding) EncodedBytes() int { return e.encodedBytes() }

// AppendBinary appends the self-delimiting binary encoding of e to dst.
func (e Encoding) AppendBinary(dst []byte) ([]byte, error) { return e.appendBinary(dst) }

// Kind returns the encoding kind ID of e.
func (e Encoding) Kind() uint8 { return e.kind }

// Width returns the bit width metadata of e.
func (e Encoding) Width() uint8 { return e.width }

// Count returns the logical row count of e.
func (e Encoding) Count() int { return e.count }

// Reset resets s for encoding a new shape.
func (s *VCCShapeScratch) Reset() { s.reset() }

// MaybeEncodeShapeVCC1 checks whether indep can be replaced by a strictly
// smaller CrossDelta or CrossFD stream referencing an earlier hole in the shape.
func (s *VCCShapeScratch) MaybeEncodeShapeVCC1(hole int, indep Encoding) (Encoding, bool) {
	return s.maybeEncodeShapeVCC1(hole, indep)
}

// View accessors.
func (v View) Kind() uint8                { return v.kind }
func (v View) Width() uint8               { return v.width }
func (v View) Count() int                 { return v.count }
func (v View) DictCount() int             { return v.dictCount }
func (v View) DictDir() []byte            { return v.dictDir }
func (v View) DictData() []byte           { return v.dictData }
func (v View) Data() []byte               { return v.data }
func (v View) Encoded() int               { return v.encoded }
func (v View) Dict() *tabledict.TableDict { return v.dict }
func (v View) WithDict(d *tabledict.TableDict) View {
	v.dict = d
	return v
}

// AppendBinary appends the raw encoded stream bytes to dst.
func (v View) AppendBinary(dst []byte) []byte { return v.appendBinary(dst) }

// AppendValue appends row's canonical byte spelling to dst.
func (v View) AppendValue(dst []byte, row int) ([]byte, bool) { return v.appendValue(dst, row) }

// Validate performs fail-closed validation on v.
func (v View) Validate() error { return v.validate() }

// ValidateCrossDeltaRef validates a CrossDelta stream against its reference hole.
func (v View) ValidateCrossDeltaRef(hole int, ref *View) bool {
	return v.validateCrossDeltaRef(hole, ref)
}

// ValidateCrossFDRef validates a CrossFD stream against its reference hole.
func (v View) ValidateCrossFDRef(hole int, ref *View) bool {
	return v.validateCrossFDRef(hole, ref)
}

// ShapeCoordinate maps (rank, ordinal) to physical rank for rank-affine streams
// or ordinal for all other streams.
func (v *View) ShapeCoordinate(rank, ordinal int) int { return v.shapeCoordinate(rank, ordinal) }

// MatchesShapeRows verifies the stream row count matches leafRows (rank-affine)
// or shapeRows (all other streams).
func (v *View) MatchesShapeRows(shapeRows, leafRows int) bool {
	return v.matchesShapeRows(shapeRows, leafRows)
}

// DictionaryEntry returns the raw spelling for dictionary entry id.
func (v View) DictionaryEntry(id int) ([]byte, bool) { return v.dictionaryEntry(id) }

// VCCIntAt decodes the integer/date ordinal value for VCC1 cross-delta references.
func (v View) VCCIntAt(ordinal int) (int64, bool) { return v.vccIntAt(ordinal) }

// VCCDictIDAt decodes the dictionary code at ordinal for VCC1 cross-FD references.
func (v View) VCCDictIDAt(ordinal int) (uint32, bool) { return v.vccDictIDAt(ordinal) }

// DecodeCrossDeltaAt decodes one CrossDelta row given its reference value.
func (v View) DecodeCrossDeltaAt(ordinal int, refVal int64) (val int64, isDate, ok bool) {
	return v.decodeCrossDeltaAt(ordinal, refVal)
}

// AppendCrossDeltaAt appends the canonical spelling of one CrossDelta row.
func (v View) AppendCrossDeltaAt(dst []byte, ordinal int, refVal int64) ([]byte, bool) {
	return v.appendCrossDeltaAt(dst, ordinal, refVal)
}

// DecodeCrossDeltaBatchInto batch-decodes all CrossDelta rows using vcd1 SIMD add.
func (v View) DecodeCrossDeltaBatchInto(dst, colA, unpackTmp []int64) bool {
	return v.decodeCrossDeltaBatchInto(dst, colA, unpackTmp)
}

// CrossFDIDAt resolves the dependent dictionary ID at ordinal given refID.
func (v View) CrossFDIDAt(ordinal int, refID uint32) (int, bool) {
	return v.crossFDIDAt(ordinal, refID)
}

// AppendCrossFDAt appends the dependent spelling at ordinal given refID.
func (v View) AppendCrossFDAt(dst []byte, ordinal int, refID uint32) ([]byte, bool) {
	return v.appendCrossFDAt(dst, ordinal, refID)
}

// VCCAppendCanonicalInt appends v as a canonical decimal integer spelling.
func VCCAppendCanonicalInt(dst []byte, v int64) []byte { return vccAppendCanonicalInt(dst, v) }

// VCCCanonicalIntLen returns the byte length of the canonical decimal spelling of v.
func VCCCanonicalIntLen(v int64) int { return vccCanonicalIntLen(v) }

// AppendCompactDate appends a quoted YYYY-MM-DD date spelling for ordinal.
func AppendCompactDate(dst []byte, ordinal int32) []byte { return appendCompactDate(dst, ordinal) }

// DaysBeforeYear returns the proleptic Gregorian day ordinal for Jan 1 of year.
func DaysBeforeYear(year int) int { return compactDaysBeforeYear(year) }

// ReadBits reads width bits at bit offset bit from little-endian data.
func ReadBits(data []byte, bit, width int) uint64 { return compactReadBits(data, bit, width) }

// ReadUvarint decodes an unsigned varint from src.
func ReadUvarint(src []byte) (value uint64, n int, ok bool) { return readCompactUvarint(src) }

// PackedDeltaIntegerAt decodes one row from a DeltaPack stream.
func (v View) PackedDeltaIntegerAt(row int) (int64, bool) { return v.vccPackedDeltaIntAt(row) }

// IntegerEqual counts rows equal to needle when the stream supports integer scans.
func (v View) IntegerEqual(needle int64) (matched int, supported bool) {
	return v.countIntegerEqual(needle)
}

// IntegerOrdered counts rows matching needle under op when supported.
func (v View) IntegerOrdered(needle int64, op UnifiedIntegerOrder) (matched int, supported bool) {
	return v.countIntegerOrdered(needle, op)
}

// IntegerInterval counts rows inside interval when supported.
func (v View) IntegerInterval(interval UnifiedIntegerInterval) (matched int, supported bool) {
	return v.countIntegerInterval(interval)
}

// SpellingEqual counts rows matching the exact canonical JSON spelling needle.
func (v View) SpellingEqual(needle, scratch []byte) (matched int, out []byte, supported bool) {
	return v.countSpellingEqual(needle, scratch)
}

// NumberEqual counts rows numerically equal to JSON number needle.
func (v View) NumberEqual(needle []byte, needleInt int64, needleIsInt bool, scratch []byte, ids []uint64) (matched int, out []byte, outIDs []uint64, supported bool) {
	return v.countNumberEqual(needle, needleInt, needleIsInt, scratch, ids)
}

// DateOrdinal parses a quoted YYYY-MM-DD JSON date into its day ordinal.
func DateOrdinal(needle []byte) (int32, bool) {
	return compactDateOrdinal(needle)
}

// UnpackPackedDeltaIntAt is an alias for PackedDeltaIntegerAt.
func (v View) ScanBinarySearchExc16(exc []byte, stride, count, ordinal int) (int, bool) {
	return scanBinarySearchExc16(exc, stride, count, ordinal)
}

// AppendStreamHoleVCC1 decodes one hole stream while maintaining reference
// caches for subsequent CrossDelta or CrossFD holes in the same shape.
func AppendStreamHoleVCC1(
	dst []byte,
	stream View,
	hole, coord int,
	hasVCC1 bool,
	refInt *[VCCMaxRefHoles]int64,
	refDict *[VCCMaxRefHoles]uint32,
	refIntMask, refDictMask *uint16,
) ([]byte, bool) {
	switch stream.kind {
	case compactStreamFOR, compactStreamDelta, compactStreamDeltaPack, compactStreamDate:
		if hasVCC1 && hole < vccMaxRefHoles {
			val, ok := stream.vccIntAt(coord)
			if !ok {
				return dst, false
			}
			refInt[hole] = val
			*refIntMask |= 1 << uint(hole)
			if stream.kind == compactStreamDate {
				return appendCompactDate(dst, int32(val)), true
			}
			return AppendCanonicalInt(dst, val), true
		}
		return stream.appendValue(dst, coord)
	case compactStreamDictionary:
		if stream.dictCount == 1 && stream.width == 0 {
			if hasVCC1 && hole < vccMaxRefHoles {
				refDict[hole] = 0
				*refDictMask |= 1 << uint(hole)
			}
			return append(dst, stream.dictData...), true
		}
		if hasVCC1 && hole < vccMaxRefHoles {
			id, ok := stream.vccDictIDAt(coord)
			if !ok {
				return dst, false
			}
			refDict[hole] = id
			*refDictMask |= 1 << uint(hole)
			val, entryOK := stream.dictionaryEntry(int(id))
			if !entryOK {
				return dst, false
			}
			return append(dst, val...), true
		}
		return stream.appendValue(dst, coord)
	case compactStreamCrossDelta:
		if !hasVCC1 || len(stream.data) < vccCrossDeltaHdrBytes {
			return dst, false
		}
		refHole := int(stream.data[0]) | int(stream.data[1])<<8
		if refHole >= hole || refHole >= vccMaxRefHoles || *refIntMask&(1<<uint(refHole)) == 0 {
			return dst, false
		}
		return stream.appendCrossDeltaAt(dst, coord, refInt[refHole])
	case compactStreamCrossFD:
		if !hasVCC1 || len(stream.data) < vccCrossFDHdrBytes {
			return dst, false
		}
		refHole := int(stream.data[0]) | int(stream.data[1])<<8
		if refHole >= hole || refHole >= vccMaxRefHoles || *refDictMask&(1<<uint(refHole)) == 0 {
			return dst, false
		}
		return stream.appendCrossFDAt(dst, coord, refDict[refHole])
	default:
		return stream.appendValue(dst, coord)
	}
}

// RankAffine helpers for shape-level compressed queries over RankLayout.
func (v View) RankAffineIsNumber() bool                 { return v.rankAffineIsNumber() }
func (v View) RankAffineInteger(rank int) (int64, bool) { return v.rankAffineInteger(rank) }

// RankAffineFindInteger returns the physical rank for value in a rank-affine
// stream without boxing a RankLayout interface.
func (v View) RankAffineFindInteger(value int64) (rank int, found bool) {
	return v.rankAffineFindInteger(value)
}

// RankAffineFindSpelling returns the physical rank for needle in a rank-affine
// stream without boxing a RankLayout interface.
func (v View) RankAffineFindSpelling(needle []byte) (rank int, found bool) {
	return v.rankAffineFindSpelling(needle)
}

// RankAffineParams returns the (first, step) arithmetic parameters of a bare
// numeric rank-affine stream without boxing a RankLayout interface.
func (v View) RankAffineParams() (first, step int64, ok bool) {
	if !v.rankAffineIsNumber() {
		return 0, 0, false
	}
	return int64(binary.LittleEndian.Uint64(v.data[2:])),
		int64(binary.LittleEndian.Uint64(v.data[10:])),
		true
}

// RankAffineOrderedRange returns the contiguous physical rank range [lo, hi)
// within [0, rows) satisfying op(val, needle) for a bare numeric rank-affine
// stream, without boxing a RankLayout interface.
func (v View) RankAffineOrderedRange(rows int, needle int64, op UnifiedIntegerOrder) (lo, hi int, ok bool) {
	if !v.rankAffineIsNumber() || !validUnifiedIntegerOrder(op) || rows < 0 {
		return 0, 0, false
	}
	if rows == 0 {
		return 0, 0, true
	}
	firstVal := int64(binary.LittleEndian.Uint64(v.data[2:]))
	step := int64(binary.LittleEndian.Uint64(v.data[10:]))
	first := prefixIntegerOrderedMatch(firstVal, step, 0, needle, op)
	last := prefixIntegerOrderedMatch(firstVal, step, rows-1, needle, op)
	if first == last {
		if first {
			return 0, rows, true
		}
		return 0, 0, true
	}
	l, r := 0, rows
	for l < r {
		mid := int(uint(l+r) >> 1)
		if prefixIntegerOrderedMatch(firstVal, step, mid, needle, op) == first {
			l = mid + 1
		} else {
			r = mid
		}
	}
	if first {
		return 0, l, true
	}
	return l, rows, true
}

func (v View) RankAffineShapeEqual(layout RankLayout, shape int, value int64) int {
	return rankAffineShapeEqual(layout, v, shape, value)
}
func (v View) RankAffineShapeOrdered(layout RankLayout, shape int, needle int64, op UnifiedIntegerOrder) (int, bool) {
	return rankAffineShapeOrdered(layout, v, shape, needle, op)
}
func (v View) RankAffineShapeInterval(layout RankLayout, shape int, interval UnifiedIntegerInterval) (int, bool) {
	return rankAffineShapeInterval(layout, v, shape, interval)
}
func (v View) RankAffineShapeExtrema(layout RankLayout, shape int) (minimum, maximum int64, found, supported bool) {
	return rankAffineShapeExtrema(layout, v, shape)
}

// ValidIntegerFORData reports whether v holds a valid integer FOR payload.
func (v View) ValidIntegerFORData() bool { return v.validIntegerFORData() }

// BarePrefixIntegerArithmetic reports the affine parameters for bare linear PrefixInt streams.
func (v View) BarePrefixIntegerArithmetic() (first, step int64, ok bool) {
	return v.barePrefixIntegerArithmetic()
}

// CountIntegerExtrema computes exact min/max bounds for integer streams.
func (v View) CountIntegerExtrema() (minimum, maximum int64, found, supported bool) {
	return v.countIntegerExtrema()
}

// RestartInteger decodes a row from a varint-delta restart stream.
func (v View) RestartInteger(row, prefix int) (int64, bool) { return v.restartInteger(row, prefix) }

// PackedDeltaInteger decodes a row from a packed-delta stream.
func (v View) PackedDeltaInteger(row int) (int64, bool) {
	return v.packedDeltaInteger(row)
}

// PrefixInteger decodes the integer payload from a PrefixInt stream.
func (v View) PrefixInteger(row int) (int64, bool) { return v.prefixInteger(row) }

// IsVCCIntBaseKind reports whether kind can serve as a CrossDelta reference base.
func IsVCCIntBaseKind(kind uint8) bool { return isVCCIntBaseKind(kind) }

// VCCPackedBytes returns the byte count needed for rows bit-packed values of width bw.
func VCCPackedBytes(rows int, bw uint8) int { return vccPackedBytes(rows, bw) }

// PackedIntegerAt decodes the integer value at row for FOR/Delta/DeltaPack/Date streams.
func (v View) IntegerAt(row int) (int64, bool) { return v.vccIntAt(row) }

// DictionaryIDAt returns the dictionary code for row.
func (v View) DictionaryIDAt(row int) (uint32, bool) { return v.vccDictIDAt(row) }
