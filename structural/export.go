package structural

import (
	"net/netip"

	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/templatepage"
)

const (
	// Magic0 is the first byte of the structural VS v1 frame header.
	Magic0 = structuralMagic0
	// Magic1 is the second byte of the structural VS v1 frame header.
	Magic1 = structuralMagic1
	// Version is the supported structural VS frame format version.
	Version = structuralVersion
	// HeaderLen is the fixed byte length of a structural VS v1 header.
	HeaderLen = structuralHdrLen
	// MaxRows is the safety bound on rows in a structural VS v1 column.
	MaxRows = structuralMaxRows
)

// HasHeader reports whether src starts with a valid structural VS v1 header.
func HasHeader(src []byte) bool {
	return hasStructuralHeader(src)
}

// AppendHeader appends an 8-byte structural VS v1 header for kind and rows.
func AppendHeader(dst []byte, kind StructuralKind, rows int) []byte {
	return appendStructuralHeader(dst, kind, rows)
}

// EncodeBestInto encodes rows into dst[:0] only when a non-raw representation
// is strictly smaller than limit bytes; otherwise it returns (dst, StructuralRaw).
func EncodeBestInto(dst []byte, rows [][]byte, limit int, scratch *StructuralScratch) ([]byte, StructuralKind) {
	if len(rows) == 0 || limit <= structuralHdrLen {
		return dst, StructuralRaw
	}
	enc, kind := EncodeStructuralStringsInto(dst[:0], rows, scratch)
	if kind == StructuralRaw || len(enc) >= limit {
		return dst, StructuralRaw
	}
	return enc, kind
}

// DecodeStructuralColumnAdmittedInto parses an already-validated structural
// column into dst without re-walking FSST symbol/code tables. Callers must
// only pass bytes that were previously verified fail-closed.
func DecodeStructuralColumnAdmittedInto(dst *StructuralColumn, src []byte) error {
	return dst.open(src, false)
}

// TryEncodeTimestamps encodes RFC3339/SQL timestamps into a structural VS v1
// timestamp column using reusable scratch buffers.
func TryEncodeTimestamps(dst []byte, rows [][]byte, scratch *StructuralScratch) ([]byte, bool) {
	return tryEncodeTimestamps(dst, rows, scratch)
}

// TryEncodeUUIDs encodes canonical UUID strings into a structural VS v1 UUID
// column using reusable scratch buffers.
func TryEncodeUUIDs(dst []byte, rows [][]byte, scratch *StructuralScratch) ([]byte, bool) {
	return tryEncodeUUIDs(dst, rows, scratch)
}

// TryEncodeIPs encodes IPv4/IPv6 strings into a structural VS v1 IP column
// using reusable scratch buffers.
func TryEncodeIPs(dst []byte, rows [][]byte, scratch *StructuralScratch) ([]byte, bool) {
	return tryEncodeIPs(dst, rows, scratch)
}

// TryEncodeALP encodes exact JSON decimal spellings into a structural VS v1
// ALP1 column using reusable scratch buffers.
func TryEncodeALP(dst []byte, rows [][]byte, sc *alp.ALPScratch) ([]byte, bool) {
	return tryEncodeALP(dst, rows, sc)
}

// ParseTimestampStrict parses a strict RFC3339/SQL timestamp spelling into Unix
// nanoseconds, separator, fractional digit count, and timezone suffix.
func ParseTimestampStrict(b []byte) (nanos int64, sep byte, frac uint8, suffix []byte, ok bool) {
	return parseTimestampStrict(b)
}

// ParseUUIDStrict parses a canonical 36-byte UUID string into dst[:16].
func ParseUUIDStrict(dst, src []byte) (upper bool, ok bool) {
	return parseUUIDStrict(dst, src)
}

// FormatUUID appends the canonical 36-byte UUID string for the 16 raw bytes in src.
func FormatUUID(dst, src []byte, upper bool) []byte {
	return formatUUID(dst, src, upper)
}

// ParseIPv4Strict parses a canonical dotted-quad IPv4 address.
func ParseIPv4Strict(b []byte) ([4]byte, bool) {
	return parseIPv4Strict(b)
}

// ParseIPStrict parses a canonical IPv4 or IPv6 address (excluding zones and
// IPv4-mapped IPv6 forms).
func ParseIPStrict(b []byte) (netip.Addr, bool) {
	return parseIPStrict(b)
}

// TimestampUnitScale returns the nanosecond scale factor for frac fractional digits.
func TimestampUnitScale(frac uint8) int64 {
	return timestampUnitScale(frac)
}

// IsLeapYear reports whether y is a Gregorian leap year.
func IsLeapYear(y int) bool {
	return isLeapYear(y)
}

// DaysInMonth returns the number of days in month m (1..12) of year y.
func DaysInMonth(y, m int) int {
	return daysInMonth(y, m)
}

// DaysFromCivil returns days since the Unix epoch (1970-01-01) for civil date (y, m, d).
func DaysFromCivil(y, m, d int) int64 {
	return daysFromCivil(y, m, d)
}

// UnpackBitsAt reads the packed width-bit unsigned integer for row from data.
func UnpackBitsAt(data []byte, row int, width uint8) uint64 {
	return unpackBitsAt(data, row, width)
}

// CandBuf returns the reusable candidate buffer inside s.
func (s *StructuralScratch) CandBuf() []byte { return s.candBuf }

// SetCandBuf stores buf back into s for zero-allocation reuse.
func (s *StructuralScratch) SetCandBuf(buf []byte) { s.candBuf = buf }

// RawBuf returns the reusable raw scratch buffer inside s.
func (s *StructuralScratch) RawBuf() []byte { return s.rawBuf }

// SetRawBuf stores buf back into s for zero-allocation reuse.
func (s *StructuralScratch) SetRawBuf(buf []byte) { s.rawBuf = buf }

// FSST returns the embedded structuralfsst scratch workspace.
func (s *StructuralScratch) FSST() *structuralfsst.Scratch { return &s.fsst }

// ALP returns the embedded ALP scratch workspace.
func (s *StructuralScratch) ALP() *alp.ALPScratch { return &s.alp }

// Template returns the embedded VTP1 templatepage encode scratch workspace.
func (s *StructuralScratch) Template() *templatepage.EncodeScratch { return &s.template }

// Open decodes and optionally validates a structural VS v1 column from src.
func (c *StructuralColumn) Open(src []byte, validate bool) error {
	return c.open(src, validate)
}

// RowLen returns the exact decoded byte length of row without allocating.
func (c *StructuralColumn) RowLen(row int) (int, bool) {
	return c.rowLen(row)
}

// RawOffsets returns the block-checkpointed offset directory for StructuralRaw columns.
func (c *StructuralColumn) RawOffsets() RawOffsetIndex { return c.rawOff }

// RawData returns the raw payload slice for StructuralRaw columns.
func (c *StructuralColumn) RawData() []byte { return c.rawData }

// FSST returns the embedded structuralfsst decoder when Kind() == StructuralFSST.
func (c *StructuralColumn) FSST() *structuralfsst.Decoder { return &c.fsst }

// ALP returns the embedded ALP1 view when Kind() == StructuralALP.
func (c *StructuralColumn) ALP() *alp.ALPView { return &c.alp }

// TimestampBase returns the baseline Unix nanosecond timestamp.
func (c *StructuralColumn) TimestampBase() int64 { return c.tsBase }

// TimestampScale returns nanoseconds per stored delta unit.
func (c *StructuralColumn) TimestampScale() int64 { return c.tsScale }

// TimestampWidth returns the bit width of packed timestamp deltas.
func (c *StructuralColumn) TimestampWidth() uint8 { return c.tsWidth }

// TimestampData returns the packed timestamp delta byte slice.
func (c *StructuralColumn) TimestampData() []byte { return c.tsData }

// TimestampMinDelta returns the minimum stored timestamp delta.
func (c *StructuralColumn) TimestampMinDelta() uint64 { return c.tsMinDelta }

// TimestampMaxDelta returns the maximum stored timestamp delta.
func (c *StructuralColumn) TimestampMaxDelta() uint64 { return c.tsMaxDelta }

// TimestampSep returns the timestamp separator byte ('T' or ' ').
func (c *StructuralColumn) TimestampSep() byte { return c.tsSep }

// TimestampFrac returns the number of fractional second digits.
func (c *StructuralColumn) TimestampFrac() uint8 { return c.tsFrac }

// TimestampSuffix returns the timezone suffix bytes (e.g. "Z" or "+00:00").
func (c *StructuralColumn) TimestampSuffix() []byte { return c.tsSuffix }

// ClampTimestampUnitBounds converts signed nanosecond bounds into unsigned
// delta bounds relative to TimestampBase without int64 overflow.
func (c *StructuralColumn) ClampTimestampUnitBounds(lo, hi int64, loIncl, hiIncl bool) (uint64, uint64, bool) {
	return c.clampTimestampUnitBounds(lo, hi, loIncl, hiIncl)
}

// IPSize returns 4 for IPv4 or 16 for IPv6 when Kind() == StructuralIP.
func (c *StructuralColumn) IPSize() uint8 { return c.ipSize }

// IPData returns the packed raw IP byte slice when Kind() == StructuralIP.
func (c *StructuralColumn) IPData() []byte { return c.ipData }

// Raw returns the full encoded VS v1 frame slice backing c.
func (c *StructuralColumn) Raw() []byte { return c.raw }

// UUIDCaseMode returns 0 (all lower), 1 (all upper), or 2 (bitmap) for StructuralUUID columns.
func (c *StructuralColumn) UUIDCaseMode() uint8 { return c.uuidCaseMode }

// UUIDCaseBits returns the 1-bit/row case bitmap when UUIDCaseMode() == 2.
func (c *StructuralColumn) UUIDCaseBits() []byte { return c.uuidCaseBits }

// UUIDData returns the packed 16-byte UUID array when Kind() == StructuralUUID.
func (c *StructuralColumn) UUIDData() []byte { return c.uuidData }

// EncodeRawOffsets appends a 16-row checkpointed offset directory for rows.
func EncodeRawOffsets(dst []byte, rows [][]byte) []byte {
	return encodeRawOffsets(dst, rows)
}

// CountRangeU32Scalar counts little-endian uint32 lanes in data[:rows*4] within
// the inclusive interval [lo, hi] using portable scalar code.
func CountRangeU32Scalar(data []byte, rows int, lo, hi uint32) int {
	return countStructuralRangeU32Scalar(data, rows, lo, hi)
}
