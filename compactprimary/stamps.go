package compactprimary

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibecodec/compactstream"
)

// The stamp section is the last section of a stamped compact stripe (flag
// bit 1). Its 16-byte header is i64 base wall, i32 base logical, u8 wall
// width, u8 logical width, u8 mode and u8 index width. The base is the
// smallest wall time and the smallest logical counter, and every stored wall
// or logical value is a fixed-width bit-packed delta from it, so one row's
// stamp decodes in O(1).
//
//   - Mode 0 (direct): rows wall deltas, then rows logical deltas. The index
//     width is zero.
//   - Mode 1 (dictionary): a u16 entry count n >= 2, then n wall deltas and n
//     logical deltas of the distinct stamps in ascending (wall, logical)
//     order, then rows indexes of index width bits.
//
// Each packed run is padded to a byte. The writer measures both modes and
// keeps the smaller one, preferring direct on a tie, so the section is a pure
// function of the rows' stamps.
const (
	StampHeaderBytes    = 16
	StampModeDirect     = 0
	StampModeDictionary = 1
	stampDictCountBytes = 2
)

// RowStamp is a hybrid logical clock stamp attached to a stripe row.
type RowStamp struct {
	Wall    int64
	Logical int32
}

// IsZero reports whether s is the zero stamp.
func (s RowStamp) IsZero() bool { return s.Wall == 0 && s.Logical == 0 }

// Valid reports whether s has non-negative wall and logical components.
func (s RowStamp) Valid() bool { return s.Wall >= 0 && s.Logical >= 0 }

// CompareRowStamps orders two RowStamps lexicographically by (Wall, Logical).
func CompareRowStamps(a, b RowStamp) int {
	if a.Wall != b.Wall {
		if a.Wall < b.Wall {
			return -1
		}
		return 1
	}
	if a.Logical != b.Logical {
		if a.Logical < b.Logical {
			return -1
		}
		return 1
	}
	return 0
}

func packedBytes(count, width int) int { return (count*width + 7) / 8 }

// StampSectionCeiling bounds the serialized byte length of a stamp section
// for rows: direct mode uses at most 63 wall bits and 31 logical bits per row.
func StampSectionCeiling(rows int) int {
	return StampHeaderBytes + packedBytes(rows, 63) + packedBytes(rows, 31)
}

// AppendStampSection appends the canonical stamp section of stamps (one per
// row in rank order). Every stamp must be nonzero and valid. entries is
// reusable scratch; the grown slice is returned for caller reuse.
func AppendStampSection(
	dst []byte,
	stamps []RowStamp,
	entries []RowStamp,
) ([]byte, []RowStamp, error) {
	rows := len(stamps)
	if rows == 0 || rows > StripeMaxRows {
		return dst, entries, fmt.Errorf("%w: compact stripe stamp rows", ErrInvalidWrite)
	}
	base := RowStamp{Wall: 1<<63 - 1, Logical: 1<<31 - 1}
	var top RowStamp
	for _, stamp := range stamps {
		if stamp.IsZero() || !stamp.Valid() {
			return dst, entries, fmt.Errorf("%w: compact stripe row stamp", ErrInvalidWrite)
		}
		base.Wall, top.Wall = min(base.Wall, stamp.Wall), max(top.Wall, stamp.Wall)
		base.Logical, top.Logical = min(base.Logical, stamp.Logical), max(top.Logical, stamp.Logical)
	}
	wallWidth := bits.Len64(uint64(top.Wall - base.Wall))
	logicalWidth := bits.Len32(uint32(top.Logical - base.Logical))
	direct := StampHeaderBytes +
		packedBytes(rows, wallWidth) + packedBytes(rows, logicalWidth)

	mode, count, indexWidth, size := StampModeDirect, rows, 0, direct
	if wallWidth+logicalWidth != 0 {
		entries = append(entries[:0], stamps...)
		slices.SortFunc(entries, CompareRowStamps)
		entries = slices.Compact(entries)
		if n := len(entries); n >= 2 {
			width := bits.Len(uint(n - 1))
			dictionary := StampHeaderBytes + stampDictCountBytes +
				packedBytes(n, wallWidth) + packedBytes(n, logicalWidth) +
				packedBytes(rows, width)
			if dictionary < direct {
				mode, count, indexWidth, size = StampModeDictionary, n, width, dictionary
			}
		}
	}

	start := len(dst)
	dst = slices.Grow(dst, size)[:start+size]
	section := dst[start:]
	clear(section)
	binary.LittleEndian.PutUint64(section[0:], uint64(base.Wall))
	binary.LittleEndian.PutUint32(section[8:], uint32(base.Logical))
	section[12] = byte(wallWidth)
	section[13] = byte(logicalWidth)
	section[14] = byte(mode)
	section[15] = byte(indexWidth)
	body := section[StampHeaderBytes:]
	values := stamps
	if mode == StampModeDictionary {
		binary.LittleEndian.PutUint16(body, uint16(count))
		body = body[stampDictCountBytes:]
		values = entries
	}
	walls := body[:packedBytes(count, wallWidth)]
	logicals := body[len(walls) : len(walls)+packedBytes(count, logicalWidth)]
	for at, stamp := range values {
		compactstream.CompactPutBits(walls, at*wallWidth, wallWidth, uint64(stamp.Wall-base.Wall))
		compactstream.CompactPutBits(logicals, at*logicalWidth, logicalWidth, uint64(uint32(stamp.Logical-base.Logical)))
	}
	if mode == StampModeDictionary {
		indexes := body[len(walls)+len(logicals):]
		for row, stamp := range stamps {
			index, _ := slices.BinarySearchFunc(entries, stamp, CompareRowStamps)
			compactstream.CompactPutBits(indexes, row*indexWidth, indexWidth, uint64(index))
		}
	}
	return dst, entries, nil
}

// StampView is the decoded read-only view over a stamped stripe's stamp section.
type StampView struct {
	base         RowStamp
	wallWidth    int
	logicalWidth int
	indexWidth   int
	entries      int // dictionary entries; 0 in direct mode
	walls        []byte
	logicals     []byte
	indexes      []byte
}

// StampLayout reads the section geometry from raw's header and, in dictionary
// mode, its entry count. raw must begin at the stamp section.
func StampLayout(raw []byte, rows int) (view StampView, size int, ok bool) {
	if len(raw) < StampHeaderBytes || rows <= 0 {
		return StampView{}, 0, false
	}
	view = StampView{
		base: RowStamp{
			Wall:    int64(binary.LittleEndian.Uint64(raw[0:])),
			Logical: int32(binary.LittleEndian.Uint32(raw[8:])),
		},
		wallWidth: int(raw[12]), logicalWidth: int(raw[13]), indexWidth: int(raw[15]),
	}
	if !view.base.Valid() || view.wallWidth > 63 || view.logicalWidth > 31 {
		return StampView{}, 0, false
	}
	count, body := rows, StampHeaderBytes
	switch raw[14] {
	case StampModeDirect:
		if view.indexWidth != 0 {
			return StampView{}, 0, false
		}
	case StampModeDictionary:
		if len(raw) < StampHeaderBytes+stampDictCountBytes {
			return StampView{}, 0, false
		}
		count = int(binary.LittleEndian.Uint16(raw[StampHeaderBytes:]))
		if count < 2 || count > rows || view.indexWidth != bits.Len(uint(count-1)) {
			return StampView{}, 0, false
		}
		view.entries = count
		body += stampDictCountBytes
	default:
		return StampView{}, 0, false
	}
	wallBytes := packedBytes(count, view.wallWidth)
	logicalBytes := packedBytes(count, view.logicalWidth)
	size = body + wallBytes + logicalBytes + packedBytes(rows, view.indexWidth)
	if len(raw) < size {
		return StampView{}, 0, false
	}
	view.walls = raw[body : body+wallBytes]
	view.logicals = raw[body+wallBytes : body+wallBytes+logicalBytes]
	view.indexes = raw[body+wallBytes+logicalBytes : size]
	return view, size, true
}

// OpenStamps decodes a stamp section occupying exactly raw for rows.
func OpenStamps(raw []byte, rows int) (StampView, bool) {
	view, size, ok := StampLayout(raw, rows)
	return view, ok && size == len(raw)
}

// StampSectionBytes returns the size of the stamp section at payload[end:],
// or 0 when stamped is false. ok is false for a truncated or malformed section.
func StampSectionBytes(payload []byte, rows int, stamped bool, end uint64) (int, bool) {
	if !stamped {
		return 0, true
	}
	if end > uint64(len(payload)) {
		return 0, false
	}
	_, size, ok := StampLayout(payload[end:], rows)
	return size, ok
}

// Entries returns the dictionary entry count, or 0 in direct mode.
func (s *StampView) Entries() int { return s.entries }

// Base returns the minimum (Wall, Logical) stamp offset of the section.
func (s *StampView) Base() RowStamp { return s.base }

// WallWidth returns the packed bit width of wall deltas.
func (s *StampView) WallWidth() int { return s.wallWidth }

// LogicalWidth returns the packed bit width of logical deltas.
func (s *StampView) LogicalWidth() int { return s.logicalWidth }

// IndexWidth returns the packed bit width of dictionary indexes (0 in direct mode).
func (s *StampView) IndexWidth() int { return s.indexWidth }

// Walls returns the raw packed wall-delta bytes.
func (s *StampView) Walls() []byte { return s.walls }

// Logicals returns the raw packed logical-delta bytes.
func (s *StampView) Logicals() []byte { return s.logicals }

// Indexes returns the raw packed dictionary-index bytes (empty in direct mode).
func (s *StampView) Indexes() []byte { return s.indexes }

// NewStampView constructs a StampView from previously validated header fields
// and payload slices. Callers must ensure all slices remain valid and match
// the geometry verified by StampLayout or OpenStamps.
func NewStampView(
	base RowStamp,
	wallWidth, logicalWidth, indexWidth, entries int,
	walls, logicals, indexes []byte,
) StampView {
	return StampView{
		base:         base,
		wallWidth:    wallWidth,
		logicalWidth: logicalWidth,
		indexWidth:   indexWidth,
		entries:      entries,
		walls:        walls,
		logicals:     logicals,
		indexes:      indexes,
	}
}

// At returns row's stamp in O(1). A dictionary index past the last entry
// decodes as the zero stamp so a damaged index never reads outside the section.
func (s *StampView) At(row int) RowStamp {
	index := row
	if s.entries != 0 {
		index = int(compactstream.ReadBits(s.indexes, row*s.indexWidth, s.indexWidth))
		if index >= s.entries {
			return RowStamp{}
		}
	}
	return s.entry(index)
}

// entry returns dictionary entry i.
func (s *StampView) entry(i int) RowStamp {
	return RowStamp{
		Wall:    s.base.Wall + int64(compactstream.ReadBits(s.walls, i*s.wallWidth, s.wallWidth)),
		Logical: s.base.Logical + int32(compactstream.ReadBits(s.logicals, i*s.logicalWidth, s.logicalWidth)),
	}
}

// ValidateEntries checks that dictionary entries are nonzero, valid, and
// strictly ascending in canonical (Wall, Logical) order.
func (s *StampView) ValidateEntries() bool {
	var prev RowStamp
	for i := 0; i < s.entries; i++ {
		stamp := s.entry(i)
		if stamp.IsZero() || !stamp.Valid() {
			return false
		}
		if i > 0 && CompareRowStamps(prev, stamp) >= 0 {
			return false
		}
		prev = stamp
	}
	return true
}
