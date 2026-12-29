// Package termposting implements the canonical 4,096-row tile posting-list
// wire codec supporting Empty, AllLive, Dense, Runs, SparseMasks, and
// SparseRows encodings with deterministic SHA-256 content identities and
// zero-allocation streaming iteration.
package termposting

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

const (
	// TileChunks and TileRows define the stable universe of one independently
	// replaceable posting component (64 x 64-row chunks = 4,096 rows; dense = 512 B).
	TileChunks = 64
	TileRows   = TileChunks * 64

	// InlineBytes is the maximum encoded payload owned directly by a leaf record.
	InlineBytes     = 24
	DenseBytes      = TileRows / 8
	MaxPayloadBytes = DenseBytes

	// InlineHeaderBytes and ManifestEntryBytes are packed-format accounting constants.
	InlineHeaderBytes  = 8
	ManifestEntryBytes = 28

	componentDomain = "VJTP\x00"
)

// Codec is the canonical physical encoding of one term in one 4,096-row tile.
// Build selects the smallest encoded payload, breaking exact byte ties in
// fixed read-cost order.
type Codec uint8

const (
	Empty Codec = iota
	AllLive
	Dense
	Runs
	SparseMasks
	SparseRows
)

// Placement specifies whether the record owns the encoded bytes inline or
// references an external immutable content-addressed component.
type Placement uint8

const (
	Inline Placement = iota
	Manifest
)

// ComponentID is a deterministic 128-bit content identity derived from SHA-256.
// Callers interning components must still verify type, length, and full bytes
// on hash match.
type ComponentID [16]byte

// Posting is the compact value stored for one term in one 4,096-row tile.
type Posting struct {
	TileID       uint32
	Rows         uint16
	EncodedBytes uint16
	Codec        Codec
	Placement    Placement
	Inline       [InlineBytes]byte
	ComponentID  ComponentID
}

// Mask is one non-empty 64-row chunk relative to a posting tile.
type Mask struct {
	Chunk uint8
	Bits  uint64
}

// View is a validated immutable posting borrowing component and live.
type View struct {
	posting   Posting
	component []byte
	live      *[TileChunks]uint64
}

// Iterator streams ordered non-empty chunk masks without allocation or
// expansion into an intermediate bitmap.
type Iterator struct {
	posting   Posting
	component []byte
	live      *[TileChunks]uint64

	position    int
	chunk       int
	previousRow int
	pendingRow  int
	previousEnd int
	runStart    int
	runEnd      int
	haveRun     bool
}

var (
	// ErrInvalidPosting reports invalid inputs to Build (nil tile, dead slot,
	// or insufficient destination buffer capacity).
	ErrInvalidPosting = errors.New("termposting: invalid term posting")
	// ErrCorrupt reports an invalid, truncated, or non-canonical term posting.
	ErrCorrupt = errors.New("termposting: corrupt term posting")
)

func (c Codec) String() string {
	switch c {
	case Empty:
		return "empty"
	case AllLive:
		return "all-live"
	case Dense:
		return "dense"
	case Runs:
		return "runs"
	case SparseMasks:
		return "sparse-masks"
	case SparseRows:
		return "sparse-rows"
	default:
		return fmt.Sprintf("termposting-codec(%d)", uint8(c))
	}
}

// Build constructs the unique canonical representation for posting (which must
// be a subset of live). When the encoded payload fits inline, componentBytes
// is zero and dst is untouched. Otherwise dst[:componentBytes] holds the
// immutable component payload. The successful path performs no allocations.
func Build(
	dst []byte,
	tileID uint32,
	posting, live *[TileChunks]uint64,
) (record Posting, componentBytes int, err error) {
	if posting == nil || live == nil {
		return Posting{}, 0, fmt.Errorf("%w: nil tile", ErrInvalidPosting)
	}
	for chunk := range TileChunks {
		if posting[chunk]&^live[chunk] != 0 {
			return Posting{}, 0, fmt.Errorf("%w: posting contains a dead slot", ErrInvalidPosting)
		}
	}
	codec, encodedBytes, rows := selectCodec(posting, live)
	record = Posting{
		TileID: tileID, Rows: rows, EncodedBytes: uint16(encodedBytes),
		Codec: codec, Placement: Inline,
	}
	if encodedBytes <= InlineBytes {
		if !encodePayload(record.Inline[:encodedBytes], codec, posting) {
			return Posting{}, 0, fmt.Errorf("%w: encode inline payload", ErrInvalidPosting)
		}
		return record, 0, nil
	}
	if encodedBytes > len(dst) {
		return Posting{}, 0, fmt.Errorf("%w: component capacity %d < %d", ErrInvalidPosting, len(dst), encodedBytes)
	}
	record.Placement = Manifest
	component := dst[:encodedBytes:encodedBytes]
	if !encodePayload(component, codec, posting) {
		return Posting{}, 0, fmt.Errorf("%w: encode component payload", ErrInvalidPosting)
	}
	record.ComponentID = computeComponentID(codec, rows, component)
	return record, encodedBytes, nil
}

// Open validates placement, content identity, canonical codec choice,
// canonical varints/runs, row count, and live-slot containment once with zero
// heap allocations.
func Open(
	posting Posting,
	component []byte,
	live *[TileChunks]uint64,
) (View, error) {
	if live == nil || posting.Codec > SparseRows ||
		posting.Placement > Manifest ||
		posting.Rows > TileRows ||
		posting.EncodedBytes > MaxPayloadBytes {
		return View{}, corruptErr("record header")
	}
	encodedBytes := int(posting.EncodedBytes)
	var payload []byte
	switch posting.Placement {
	case Inline:
		if encodedBytes > InlineBytes ||
			len(component) != 0 ||
			posting.ComponentID != (ComponentID{}) ||
			!zeroTail(posting.Inline[encodedBytes:]) {
			return View{}, corruptErr("inline placement")
		}
		payload = posting.Inline[:encodedBytes:encodedBytes]
	case Manifest:
		if encodedBytes <= InlineBytes ||
			len(component) != encodedBytes ||
			posting.ComponentID == (ComponentID{}) ||
			!zeroTail(posting.Inline[:]) ||
			computeComponentID(posting.Codec, posting.Rows, component) != posting.ComponentID {
			return View{}, corruptErr("manifest placement or identity")
		}
		payload = component
	}

	var decoded [TileChunks]uint64
	rows, ok := decodePayload(&decoded, posting.Codec, payload, live)
	if !ok || rows != posting.Rows {
		return View{}, corruptErr("payload or row count")
	}
	for chunk := range TileChunks {
		if decoded[chunk]&^live[chunk] != 0 {
			return View{}, corruptErr("dead slot")
		}
	}
	codec, size, selectedRows := selectCodec(&decoded, live)
	if codec != posting.Codec || size != encodedBytes || selectedRows != posting.Rows {
		return View{}, corruptErr("non-canonical codec")
	}
	return View{posting: posting, component: component, live: live}, nil
}

// Iterator returns an independent zero-allocation cursor.
func (v View) Iterator() Iterator {
	return NewTrustedIterator(v.posting, v.component, v.live)
}

// NewTrustedIterator constructs a zero-allocation cursor over a posting that
// was already validated by Open (for example, an admitted leaf posting).
// Callers must never pass untrusted bytes; use Open for validation.
func NewTrustedIterator(posting Posting, component []byte, live *[TileChunks]uint64) Iterator {
	return Iterator{
		posting: posting, component: component, live: live,
		chunk: -1, previousRow: -1, pendingRow: -1,
	}
}

// MasksInto expands the admitted posting into caller-owned dst with zero allocations.
func (v View) MasksInto(dst *[TileChunks]uint64) bool {
	if dst == nil || v.live == nil {
		return false
	}
	var payload []byte
	if v.posting.Placement == Inline {
		n := int(v.posting.EncodedBytes)
		payload = v.posting.Inline[:n:n]
	} else {
		payload = v.component
	}
	rows, ok := decodePayload(dst, v.posting.Codec, payload, v.live)
	return ok && rows == v.posting.Rows
}

// Next returns the next ordered non-empty chunk mask.
func (it *Iterator) Next() (Mask, bool) {
	if it == nil {
		return Mask{}, false
	}
	switch it.posting.Codec {
	case Empty:
		return Mask{}, false
	case AllLive:
		for it.chunk++; it.chunk < TileChunks; it.chunk++ {
			if mask := it.live[it.chunk]; mask != 0 {
				return Mask{Chunk: uint8(it.chunk), Bits: mask}, true
			}
		}
		return Mask{}, false
	case Dense:
		payload := it.payload()
		for it.chunk++; it.chunk < TileChunks; it.chunk++ {
			start := it.chunk * 8
			if mask := binary.LittleEndian.Uint64(payload[start : start+8]); mask != 0 {
				return Mask{Chunk: uint8(it.chunk), Bits: mask}, true
			}
		}
		return Mask{}, false
	case SparseMasks:
		return it.nextSparseMask()
	case SparseRows:
		return it.nextSparseRowsMask()
	case Runs:
		return it.nextRunsMask()
	default:
		return Mask{}, false
	}
}

func (it *Iterator) payload() []byte {
	if it.posting.Placement == Inline {
		n := int(it.posting.EncodedBytes)
		return it.posting.Inline[:n:n]
	}
	return it.component
}

func (it *Iterator) nextSparseMask() (Mask, bool) {
	payload := it.payload()
	if it.position >= len(payload) {
		return Mask{}, false
	}
	token, n := trustedUvarint(payload[it.position:])
	it.position += n
	var delta, mask uint64
	if token&1 == 0 {
		delta = token >> 7
		mask = uint64(1) << ((token >> 1) & 63)
	} else {
		delta = token >> 1
		mask = binary.LittleEndian.Uint64(payload[it.position : it.position+8])
		it.position += 8
	}
	if it.chunk < 0 {
		it.chunk = int(delta)
	} else {
		it.chunk += int(delta)
	}
	return Mask{Chunk: uint8(it.chunk), Bits: mask}, true
}

func (it *Iterator) nextSparseRowsMask() (Mask, bool) {
	row, ok := it.nextSparseRow()
	if !ok {
		return Mask{}, false
	}
	chunk := row >> 6
	mask := uint64(1) << (row & 63)
	for {
		row, ok = it.readSparseRow()
		if !ok {
			break
		}
		if row>>6 != chunk {
			it.pendingRow = row
			break
		}
		mask |= uint64(1) << (row & 63)
	}
	return Mask{Chunk: uint8(chunk), Bits: mask}, true
}

func (it *Iterator) nextSparseRow() (int, bool) {
	if it.pendingRow >= 0 {
		row := it.pendingRow
		it.pendingRow = -1
		return row, true
	}
	return it.readSparseRow()
}

func (it *Iterator) readSparseRow() (int, bool) {
	payload := it.payload()
	if it.position >= len(payload) {
		return 0, false
	}
	delta, n := trustedUvarint(payload[it.position:])
	it.position += n
	it.previousRow += int(delta)
	return it.previousRow, true
}

func (it *Iterator) nextRunsMask() (Mask, bool) {
	if !it.haveRun && !it.loadRun() {
		return Mask{}, false
	}
	chunk := it.runStart >> 6
	mask := uint64(0)
	for {
		chunkEnd := min((chunk+1)<<6, it.runEnd)
		mask |= rangeMask(it.runStart&63, chunkEnd-(chunk<<6))
		it.runStart = chunkEnd
		if it.runStart < it.runEnd {
			break
		}
		it.haveRun = false
		if !it.loadRun() || it.runStart>>6 != chunk {
			break
		}
	}
	return Mask{Chunk: uint8(chunk), Bits: mask}, true
}

func (it *Iterator) loadRun() bool {
	payload := it.payload()
	if it.position >= len(payload) {
		return false
	}
	gap, n := trustedUvarint(payload[it.position:])
	it.position += n
	lengthMinusOne, n := trustedUvarint(payload[it.position:])
	it.position += n
	it.runStart = it.previousEnd + int(gap)
	it.runEnd = it.runStart + int(lengthMinusOne) + 1
	it.previousEnd = it.runEnd
	it.haveRun = true
	return true
}

func selectCodec(posting, live *[TileChunks]uint64) (Codec, int, uint16) {
	rows := 0
	fullLive := true
	for chunk := range TileChunks {
		rows += bits.OnesCount64(posting[chunk])
		fullLive = fullLive && posting[chunk] == ^uint64(0) && live[chunk] == ^uint64(0)
	}
	if rows == 0 {
		return Empty, 0, 0
	}
	if fullLive {
		return AllLive, 0, uint16(rows)
	}
	codec, size := Dense, DenseBytes
	if candidate := runsSizeBounded(posting, size); candidate < size {
		codec, size = Runs, candidate
	}
	if candidate := sparseMasksSizeBounded(posting, size); candidate < size {
		codec, size = SparseMasks, candidate
	}
	if candidate := sparseRowsSizeBounded(posting, size); candidate < size {
		codec, size = SparseRows, candidate
	}
	return codec, size, uint16(rows)
}

func encodePayload(dst []byte, codec Codec, posting *[TileChunks]uint64) bool {
	position := 0
	switch codec {
	case Empty, AllLive:
		return len(dst) == 0
	case Dense:
		if len(dst) != DenseBytes {
			return false
		}
		for chunk, mask := range posting {
			binary.LittleEndian.PutUint64(dst[chunk*8:chunk*8+8], mask)
		}
		position = len(dst)
	case SparseRows:
		previous := -1
		for chunk, mask := range posting {
			for mask != 0 {
				slot := bits.TrailingZeros64(mask)
				row := chunk*64 + slot
				position += binary.PutUvarint(dst[position:], uint64(row-previous))
				previous = row
				mask &= mask - 1
			}
		}
	case SparseMasks:
		previous, first := 0, true
		for chunk, mask := range posting {
			if mask == 0 {
				continue
			}
			delta := chunk - previous
			if first {
				delta = chunk
				first = false
			}
			if mask&(mask-1) == 0 {
				token := uint64(delta)<<7 | uint64(bits.TrailingZeros64(mask))<<1
				position += binary.PutUvarint(dst[position:], token)
			} else {
				position += binary.PutUvarint(dst[position:], uint64(delta)<<1|1)
				binary.LittleEndian.PutUint64(dst[position:position+8], mask)
				position += 8
			}
			previous = chunk
		}
	case Runs:
		previousEnd := 0
		for row := 0; row < TileRows; {
			start, ok := nextSetRow(posting, row)
			if !ok {
				break
			}
			end := start + 1
			for end < TileRows && rowSet(posting, end) {
				end++
			}
			position += binary.PutUvarint(dst[position:], uint64(start-previousEnd))
			position += binary.PutUvarint(dst[position:], uint64(end-start-1))
			previousEnd = end
			row = end
		}
	default:
		return false
	}
	return position == len(dst)
}

func decodePayload(dst *[TileChunks]uint64, codec Codec, payload []byte, live *[TileChunks]uint64) (uint16, bool) {
	clear(dst[:])
	rows := 0
	switch codec {
	case Empty:
		return 0, len(payload) == 0
	case AllLive:
		if len(payload) != 0 {
			return 0, false
		}
		for chunk, mask := range live {
			dst[chunk] = mask
			rows += bits.OnesCount64(mask)
		}
		return uint16(rows), rows != 0
	case Dense:
		if len(payload) != DenseBytes {
			return 0, false
		}
		for chunk := range TileChunks {
			mask := binary.LittleEndian.Uint64(payload[chunk*8 : chunk*8+8])
			dst[chunk] = mask
			rows += bits.OnesCount64(mask)
		}
	case SparseRows:
		position, previous := 0, -1
		for position < len(payload) {
			delta, n := canonicalUvarint(payload[position:])
			if n == 0 || delta == 0 || delta > uint64(TileRows-1-previous) {
				return 0, false
			}
			position += n
			row := previous + int(delta)
			if row < 0 || row >= TileRows {
				return 0, false
			}
			dst[row>>6] |= uint64(1) << (row & 63)
			previous = row
			rows++
		}
	case SparseMasks:
		position, previous, entries := 0, 0, 0
		for position < len(payload) {
			token, n := canonicalUvarint(payload[position:])
			if n == 0 {
				return 0, false
			}
			position += n
			var delta, mask uint64
			if token&1 == 0 {
				delta = token >> 7
				mask = uint64(1) << ((token >> 1) & 63)
			} else {
				delta = token >> 1
				if len(payload)-position < 8 {
					return 0, false
				}
				mask = binary.LittleEndian.Uint64(payload[position : position+8])
				position += 8
				if bits.OnesCount64(mask) < 2 {
					return 0, false
				}
			}
			if entries == 0 && delta >= TileChunks ||
				entries != 0 && (delta == 0 || delta > uint64(TileChunks-1-previous)) {
				return 0, false
			}
			chunk := int(delta)
			if entries != 0 {
				chunk += previous
			}
			if chunk < 0 || chunk >= TileChunks || mask == 0 {
				return 0, false
			}
			dst[chunk] = mask
			rows += bits.OnesCount64(mask)
			previous = chunk
			entries++
		}
		if entries == 0 {
			return 0, false
		}
	case Runs:
		position, previousEnd, runCount := 0, 0, 0
		for position < len(payload) {
			gap, n := canonicalUvarint(payload[position:])
			if n == 0 {
				return 0, false
			}
			position += n
			lengthMinusOne, n := canonicalUvarint(payload[position:])
			if n == 0 {
				return 0, false
			}
			position += n
			if runCount != 0 && gap == 0 {
				return 0, false
			}
			if gap > uint64(TileRows-previousEnd) {
				return 0, false
			}
			start := previousEnd + int(gap)
			length := lengthMinusOne + 1
			if length == 0 || length > uint64(TileRows-start) {
				return 0, false
			}
			end := start + int(length)
			setRange(dst, start, end)
			rows += int(length)
			previousEnd = end
			runCount++
		}
		if runCount == 0 {
			return 0, false
		}
	default:
		return 0, false
	}
	return uint16(rows), rows != 0
}

func sparseRowsSizeBounded(posting *[TileChunks]uint64, limit int) int {
	size, previous := 0, -1
	for chunk, mask := range posting {
		for mask != 0 {
			row := chunk*64 + bits.TrailingZeros64(mask)
			size += uvarintSize(uint64(row - previous))
			if size >= limit {
				return size
			}
			previous = row
			mask &= mask - 1
		}
	}
	return size
}

func sparseMasksSizeBounded(posting *[TileChunks]uint64, limit int) int {
	size, previous, first := 0, 0, true
	for chunk, mask := range posting {
		if mask == 0 {
			continue
		}
		delta := chunk - previous
		if first {
			delta = chunk
			first = false
		}
		if mask&(mask-1) == 0 {
			token := uint64(delta)<<7 | uint64(bits.TrailingZeros64(mask))<<1
			size += uvarintSize(token)
		} else {
			size += uvarintSize(uint64(delta)<<1|1) + 8
		}
		if size >= limit {
			return size
		}
		previous = chunk
	}
	return size
}

func runsSizeBounded(posting *[TileChunks]uint64, limit int) int {
	size, previousEnd := 0, 0
	for row := 0; row < TileRows; {
		start, ok := nextSetRow(posting, row)
		if !ok {
			break
		}
		end := start + 1
		for end < TileRows && rowSet(posting, end) {
			end++
		}
		size += uvarintSize(uint64(start - previousEnd))
		size += uvarintSize(uint64(end - start - 1))
		if size >= limit {
			return size
		}
		previousEnd = end
		row = end
	}
	return size
}

func canonicalUvarint(src []byte) (uint64, int) {
	if len(src) > 0 && src[0] < 0x80 {
		return uint64(src[0]), 1
	}
	value, n := binary.Uvarint(src)
	if n <= 0 || n != uvarintSize(value) {
		return 0, 0
	}
	return value, n
}

func trustedUvarint(src []byte) (uint64, int) {
	if src[0] < 0x80 {
		return uint64(src[0]), 1
	}
	return binary.Uvarint(src)
}

func uvarintSize(value uint64) int {
	size := 1
	for value >= 0x80 {
		value >>= 7
		size++
	}
	return size
}

func computeComponentID(codec Codec, rows uint16, payload []byte) ComponentID {
	const headerBytes = len(componentDomain) + 1 + 2 + 2
	var material [headerBytes + MaxPayloadBytes]byte
	copy(material[:], componentDomain)
	offset := len(componentDomain)
	material[offset] = byte(codec)
	binary.LittleEndian.PutUint16(material[offset+1:offset+3], rows)
	binary.LittleEndian.PutUint16(material[offset+3:offset+5], uint16(len(payload)))
	copy(material[headerBytes:], payload)
	sum := sha256.Sum256(material[:headerBytes+len(payload)])
	var id ComponentID
	copy(id[:], sum[:len(id)])
	return id
}

func nextSetRow(posting *[TileChunks]uint64, from int) (int, bool) {
	if from < 0 {
		from = 0
	}
	if from >= TileRows {
		return 0, false
	}
	chunk := from >> 6
	mask := posting[chunk] & (^uint64(0) << (from & 63))
	for {
		if mask != 0 {
			return chunk*64 + bits.TrailingZeros64(mask), true
		}
		chunk++
		if chunk == TileChunks {
			return 0, false
		}
		mask = posting[chunk]
	}
}

func rowSet(posting *[TileChunks]uint64, row int) bool {
	return posting[row>>6]&(uint64(1)<<(row&63)) != 0
}

func setRange(posting *[TileChunks]uint64, start, end int) {
	for start < end {
		chunk := start >> 6
		chunkEnd := min((chunk+1)<<6, end)
		posting[chunk] |= rangeMask(start&63, chunkEnd-(chunk<<6))
		start = chunkEnd
	}
}

func rangeMask(start, end int) uint64 {
	if start < 0 || end <= start || end > 64 {
		return 0
	}
	upper := ^uint64(0)
	if end != 64 {
		upper = uint64(1)<<end - 1
	}
	lower := uint64(0)
	if start != 0 {
		lower = uint64(1)<<start - 1
	}
	return upper &^ lower
}

func zeroTail(src []byte) bool {
	var combined byte
	for _, value := range src {
		combined |= value
	}
	return combined == 0
}

func corruptErr(what string) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, what)
}
