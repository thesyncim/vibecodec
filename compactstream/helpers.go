package compactstream

import (
	"encoding/binary"
	"errors"

	"github.com/thesyncim/vibecodec/structural"
)

// MaxStripeRows is the maximum row count accepted for a single compact stream
// inside a primary stripe.
const MaxStripeRows = 4 << 10

const (
	vrt1TupleHeaderBytes            = 8
	CommonPrimaryLeafMaxExtentBytes = 64 << 10
	DefaultVFDMaxExcPct             = 5
)

func vccPackedBytes(rows int, bw uint8) int {
	if bw == 0 || rows == 0 {
		return 0
	}
	return int((uint64(rows)*uint64(bw) + 7) >> 3)
}

func canonicalIntRenderedLen(value int64) int {
	sign := 0
	var magnitude uint64
	if value < 0 {
		sign = 1
		magnitude = uint64(-(value + 1)) + 1
	} else {
		magnitude = uint64(value)
	}
	digits := 1
	for magnitude >= 10 {
		magnitude /= 10
		digits++
	}
	return sign + digits
}

var (
	// ErrCorrupt is returned when a compact stream fails framing, bounds,
	// dictionary directory, or codec-specific canonical validation.
	ErrCorrupt = errors.New("compactstream: corrupt stream")
	// ErrFull is returned when an encoded stream section exceeds its uint16
	// framing limit.
	ErrFull = errors.New("compactstream: stream section exceeds uint16 limit")
	// ErrInvalidEncoding is returned when encoding parameters are out of range.
	ErrInvalidEncoding = errors.New("compactstream: invalid stream encoding")
)

// RankLayout supplies physical-rank shape membership for rank-affine streams.
// Implementations are borrowed synchronously during planning or query execution.
type RankLayout interface {
	Rows() int
	ShapeCount() int
	ShapeRows(shape int) (int, bool)
	RowShape(rank int) int
	ShapeOrdinal(end, shape int) int
}

func (s *compactStreamScratch) tryEncodeStructuralVRT1(values [][]byte, limit int) (compactStreamEncoding, bool) {
	if s.structural == nil {
		s.structural = new(structural.StructuralScratch)
	}
	dst, rows, ok := structural.TryEncodeVRT1(
		s.structuralBuf[:0], values, limit, s.skipFSST, s.structural, s.structuralRows,
	)
	s.structuralBuf = dst
	s.structuralRows = rows
	if !ok {
		return compactStreamEncoding{}, false
	}
	return compactStreamEncoding{
		kind:  compactStreamStructural,
		count: len(values),
		data:  dst,
	}, true
}

func loadUpTo8(b []byte) uint64 {
	var v uint64
	n := min(len(b), 8)
	for i := range n {
		v |= uint64(b[i]) << uint(i*8)
	}
	return v
}

// ReadCrossFDMapID reads a 1-byte or 2-byte little-endian dictionary ID from src.
func ReadCrossFDMapID(src []byte, idx, width int) int {
	return readCrossFDMapID(src, idx, width)
}

func readCrossFDMapID(src []byte, idx, width int) int {
	if width == 1 {
		return int(src[idx])
	}
	return int(binary.LittleEndian.Uint16(src[idx*2:]))
}

func scanBinarySearchExc16(exc []byte, stride, count, ordinal int) (int, bool) {
	lo, hi := 0, count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int(binary.LittleEndian.Uint16(exc[mid*stride:])) < ordinal {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < count && int(binary.LittleEndian.Uint16(exc[lo*stride:])) == ordinal {
		return lo * stride, true
	}
	return 0, false
}

// PointValueKind identifies the decoded scalar kind returned by DecodeVCC1PointCell.
type PointValueKind uint8

const (
	// PointNull represents JSON null.
	PointNull PointValueKind = iota
	// PointBool represents JSON true or false.
	PointBool
	// PointInt64 represents a canonical signed 64-bit integer.
	PointInt64
	// PointString represents an unescaped JSON string (Text holds unquoted bytes).
	PointString
	// PointRaw represents a verbatim raw JSON scalar token when keepRaw is true.
	PointRaw
)

// PointValue holds a single decoded scalar cell from a compact stream.
type PointValue struct {
	Kind    PointValueKind
	BoolVal bool
	IntVal  int64
	Text    []byte
	Raw     []byte
}

// ParsePointScalar parses a raw JSON scalar token into a PointValue.
func ParsePointScalar(raw []byte, keepRaw bool) (PointValue, bool) {
	return parseCompactPointScalar(raw, keepRaw)
}

func parseCompactPointScalar(raw []byte, keepRaw bool) (PointValue, bool) {
	v, ok := parseCompactPointRaw(raw)
	if !ok && keepRaw && len(raw) != 0 {
		return PointValue{Kind: PointRaw, Raw: raw}, true
	}
	return v, ok
}

func parseCompactPointRaw(raw []byte) (PointValue, bool) {
	if len(raw) == 0 {
		return PointValue{}, false
	}
	switch raw[0] {
	case '"':
		if len(raw) < 2 || raw[len(raw)-1] != '"' {
			return PointValue{}, false
		}
		inner := raw[1 : len(raw)-1]
		i := 0
		for ; i+8 <= len(inner); i += 8 {
			w := binary.LittleEndian.Uint64(inner[i : i+8])
			xq := w ^ 0x2222222222222222
			xb := w ^ 0x5c5c5c5c5c5c5c5c
			bad := (((w - 0x2020202020202020) &^ w) |
				((xq - 0x0101010101010101) &^ xq) |
				((xb - 0x0101010101010101) &^ xb)) & 0x8080808080808080
			if bad != 0 {
				return PointValue{}, false
			}
		}
		for ; i < len(inner); i++ {
			c := inner[i]
			if c == '\\' || c < 0x20 || c == '"' {
				return PointValue{}, false
			}
		}
		return PointValue{Kind: PointString, Text: inner, Raw: raw}, true
	case 't':
		if len(raw) == 4 && raw[1] == 'r' && raw[2] == 'u' && raw[3] == 'e' {
			return PointValue{Kind: PointBool, BoolVal: true, Raw: raw}, true
		}
		return PointValue{}, false
	case 'f':
		if len(raw) == 5 && raw[1] == 'a' && raw[2] == 'l' && raw[3] == 's' && raw[4] == 'e' {
			return PointValue{Kind: PointBool, BoolVal: false, Raw: raw}, true
		}
		return PointValue{}, false
	case 'n':
		if len(raw) == 4 && raw[1] == 'u' && raw[2] == 'l' && raw[3] == 'l' {
			return PointValue{Kind: PointNull, Raw: raw}, true
		}
		return PointValue{}, false
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		v, ok := CanonicalIntValue(raw)
		if !ok {
			return PointValue{}, false
		}
		return PointValue{Kind: PointInt64, IntVal: v, Raw: raw}, true
	default:
		return PointValue{}, false
	}
}
