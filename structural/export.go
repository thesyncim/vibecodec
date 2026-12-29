package structural

import (
	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/structuralfsst"
)

// HeaderLen is the fixed byte length of a structural VS v1 header.
const HeaderLen = structuralHdrLen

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

// ParseIPv4Strict parses a canonical dotted-quad IPv4 address.
func ParseIPv4Strict(b []byte) ([4]byte, bool) {
	return parseIPv4Strict(b)
}

// UnpackBitsAt reads the packed width-bit unsigned integer for row from data.
func UnpackBitsAt(data []byte, row int, width uint8) uint64 {
	return unpackBitsAt(data, row, width)
}

// CandBuf returns the reusable candidate buffer inside s.
func (s *StructuralScratch) CandBuf() []byte { return s.candBuf }

// SetCandBuf stores buf back into s for zero-allocation reuse.
func (s *StructuralScratch) SetCandBuf(buf []byte) { s.candBuf = buf }

// FSST returns the embedded structuralfsst scratch workspace.
func (s *StructuralScratch) FSST() *structuralfsst.Scratch { return &s.fsst }

// ALP returns the embedded ALP scratch workspace.
func (s *StructuralScratch) ALP() *alp.ALPScratch { return &s.alp }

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

// UUIDData returns the packed 16-byte UUID array when Kind() == StructuralUUID.
func (c *StructuralColumn) UUIDData() []byte { return c.uuidData }
