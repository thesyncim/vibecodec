package columnbatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// LeafMagic identifies a framed VCSB primary-leaf payload.
	LeafMagic = "VCSB"
	// LeafVersion is the wire version of the VCSB primary-leaf payload header.
	LeafVersion = uint8(2)
	// LeafHeaderBytes is the fixed byte length of a VCSB primary-leaf header:
	// magic(4) + ver(1) + flags(1) + colCount(2) + rowCount(4) + keySecLen(4) +
	// stripeSecLen(4) + skipLen(4).
	LeafHeaderBytes = 24
	// KeyRestartInterval is the number of sorted keys between restart anchors.
	KeyRestartInterval = 16
	// MaxLeafKeyBytes caps the byte length of any single primary key in a key block.
	MaxLeafKeyBytes = 256
	// MaxWideStripeBytes caps an uncompressed VCSB wide stripe payload.
	MaxWideStripeBytes = 4 << 20

	// VCSB primary-leaf flags in header byte 5.
	LeafFlagWideSkip       uint8 = 1 << 0
	LeafFlagStripeOverflow uint8 = 1 << 1
	LeafFlagKeysOverflow   uint8 = 1 << 2
	LeafFlagOrdinalKeys    uint8 = 1 << 3
	LeafFlagKnown                = LeafFlagWideSkip | LeafFlagStripeOverflow | LeafFlagKeysOverflow | LeafFlagOrdinalKeys
)

var (
	// ErrKeyBlockCorrupt reports a malformed, unsorted, or truncated VCSB key block.
	ErrKeyBlockCorrupt = errors.New("columnbatch: corrupt VCSB key block")
	// ErrLeafCorrupt reports a malformed VCSB primary-leaf payload header.
	ErrLeafCorrupt = errors.New("columnbatch: corrupt VCSB leaf header")
)

// ValidLeafFlags checks the supported primary-leaf section combinations.
func ValidLeafFlags(flags uint8) bool {
	return flags == 0 || flags&^LeafFlagKnown == 0 && flags&LeafFlagWideSkip != 0 &&
		flags&(LeafFlagOrdinalKeys|LeafFlagKeysOverflow) != LeafFlagOrdinalKeys|LeafFlagKeysOverflow
}

// LeafHeader holds the decoded 24-byte VCSB primary-leaf payload header.
type LeafHeader struct {
	Version      uint8
	Flags        uint8
	ColCount     uint16
	RowCount     uint32
	KeySecLen    uint32
	StripeSecLen uint32
	SkipLen      uint32
}

// EncodeLeafHeader writes h into dst[:LeafHeaderBytes].
func EncodeLeafHeader(dst []byte, h LeafHeader) error {
	if len(dst) < LeafHeaderBytes || h.Version != LeafVersion || !ValidLeafFlags(h.Flags) {
		return ErrLeafCorrupt
	}
	copy(dst[0:4], LeafMagic)
	dst[4] = h.Version
	dst[5] = h.Flags
	binary.LittleEndian.PutUint16(dst[6:8], h.ColCount)
	binary.LittleEndian.PutUint32(dst[8:12], h.RowCount)
	binary.LittleEndian.PutUint32(dst[12:16], h.KeySecLen)
	binary.LittleEndian.PutUint32(dst[16:20], h.StripeSecLen)
	binary.LittleEndian.PutUint32(dst[20:24], h.SkipLen)
	return nil
}

// ParseLeafHeader strictly validates and decodes the 24-byte VCSB primary-leaf header.
func ParseLeafHeader(src []byte) (LeafHeader, error) {
	if len(src) < LeafHeaderBytes {
		return LeafHeader{}, fmt.Errorf("%w: short header", ErrLeafCorrupt)
	}
	if string(src[0:4]) != LeafMagic || src[4] != LeafVersion || !ValidLeafFlags(src[5]) {
		return LeafHeader{}, fmt.Errorf("%w: magic/version/flags", ErrLeafCorrupt)
	}
	return LeafHeader{
		Version:      src[4],
		Flags:        src[5],
		ColCount:     binary.LittleEndian.Uint16(src[6:8]),
		RowCount:     binary.LittleEndian.Uint32(src[8:12]),
		KeySecLen:    binary.LittleEndian.Uint32(src[12:16]),
		StripeSecLen: binary.LittleEndian.Uint32(src[16:20]),
		SkipLen:      binary.LittleEndian.Uint32(src[20:24]),
	}, nil
}

// EncodeKeyBlockInto validates that keys are non-empty, bounded by
// MaxLeafKeyBytes, and strictly sorted, then encodes them into dst.
func EncodeKeyBlockInto(dst []byte, keys [][]byte) ([]byte, error) {
	for i, k := range keys {
		if len(k) == 0 || len(k) > MaxLeafKeyBytes {
			return dst, fmt.Errorf("%w: key %d length %d", ErrKeyBlockCorrupt, i, len(k))
		}
		if i > 0 && bytes.Compare(keys[i-1], k) >= 0 {
			return dst, fmt.Errorf("%w: keys not strictly sorted at %d", ErrKeyBlockCorrupt, i)
		}
	}
	return EncodeKeyBlock(dst, keys), nil
}

// EncodeKeyBlock encodes strictly sorted keys into a restart-anchor front-coded block.
func EncodeKeyBlock(dst []byte, keys [][]byte) []byte {
	rows := len(keys)
	if rows == 0 {
		return dst[:0]
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numRestarts * 4
	if cap(dst) < tableBytes {
		dst = make([]byte, tableBytes)
	} else {
		dst = dst[:tableBytes]
		clear(dst)
	}
	var prev []byte
	for i, key := range keys {
		dst = AppendKeyBlockEntry(dst, i, prev, key)
		prev = key
	}
	return dst
}

// AppendKeyBlockEntry appends key i into a front-coded key block whose restart
// offset table occupies dst[:numRestarts*4].
func AppendKeyBlockEntry(dst []byte, i int, prev, cur []byte) []byte {
	if i%KeyRestartInterval == 0 {
		binary.LittleEndian.PutUint32(dst[i/KeyRestartInterval*4:], uint32(len(dst)))
		dst = binary.AppendUvarint(dst, uint64(len(cur)))
		return append(dst, cur...)
	}
	shared := 0
	for shared < min(len(prev), len(cur)) && prev[shared] == cur[shared] {
		shared++
	}
	suffix := cur[shared:]
	if shared < 15 && len(suffix) < 15 {
		dst = append(dst, byte(shared<<4|len(suffix)))
	} else {
		dst = append(dst, 0xff)
		dst = binary.AppendUvarint(dst, uint64(shared))
		dst = binary.AppendUvarint(dst, uint64(len(suffix)))
	}
	return append(dst, suffix...)
}

// DecodeFrontKeyDelta decodes one non-restart front-coded (shared, suffixLen) entry.
func DecodeFrontKeyDelta(data []byte, cursor, prevLen int) (shared, suffixLen, next int, ok bool) {
	if cursor >= len(data) {
		return 0, 0, 0, false
	}
	tag := data[cursor]
	cursor++
	if tag != 0xff {
		shared = int(tag >> 4)
		suffixLen = int(tag & 0x0f)
	} else {
		s, sn := binary.Uvarint(data[cursor:])
		if sn <= 0 || s > MaxLeafKeyBytes {
			return 0, 0, 0, false
		}
		cursor += sn
		l, ln := binary.Uvarint(data[cursor:])
		if ln <= 0 || l > MaxLeafKeyBytes {
			return 0, 0, 0, false
		}
		cursor += ln
		shared, suffixLen = int(s), int(l)
	}
	if shared > prevLen || suffixLen > len(data)-cursor || shared+suffixLen > MaxLeafKeyBytes {
		return 0, 0, 0, false
	}
	return shared, suffixLen, cursor, true
}

func readRestartKey(data []byte, block, minOff int) (head []byte, next int, ok bool) {
	if block < 0 || (block+1)*4 > len(data) {
		return nil, 0, false
	}
	off := int(binary.LittleEndian.Uint32(data[block*4:]))
	if off < minOff || off >= len(data) || block > 0 && off <= int(binary.LittleEndian.Uint32(data[(block-1)*4:])) {
		return nil, 0, false
	}
	klen, n := binary.Uvarint(data[off:])
	if n <= 0 || klen == 0 || klen > MaxLeafKeyBytes || uint64(len(data)-off-n) < klen {
		return nil, 0, false
	}
	start := off + n
	end := start + int(klen)
	return data[start:end:end], end, true
}

// ValidateKeyBlock strictly verifies framing, restart offsets, key bounds, and
// strict ascending lexicographic ordering for rows keys.
func ValidateKeyBlock(data []byte, rows int) error {
	if rows < 0 {
		return fmt.Errorf("%w: negative rows", ErrKeyBlockCorrupt)
	}
	if rows == 0 {
		if len(data) != 0 {
			return fmt.Errorf("%w: trailing key bytes", ErrKeyBlockCorrupt)
		}
		return nil
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numRestarts * 4
	if tableBytes > len(data) {
		return fmt.Errorf("%w: restart table truncated", ErrKeyBlockCorrupt)
	}
	var prevBuf [MaxLeafKeyBytes]byte
	var curBuf [MaxLeafKeyBytes]byte
	prev := prevBuf[:0]
	cursor := tableBytes
	for i := range rows {
		if i%KeyRestartInterval == 0 {
			block := i / KeyRestartInterval
			off := int(binary.LittleEndian.Uint32(data[block*4:]))
			if off != cursor || off < tableBytes || off >= len(data) {
				return fmt.Errorf("%w: restart offset mismatch", ErrKeyBlockCorrupt)
			}
			head, next, ok := readRestartKey(data, block, tableBytes)
			if !ok {
				return fmt.Errorf("%w: restart key bounds", ErrKeyBlockCorrupt)
			}
			cursor = next
			if i > 0 && bytes.Compare(prev, head) >= 0 {
				return fmt.Errorf("%w: keys not strictly sorted", ErrKeyBlockCorrupt)
			}
			prev = append(prevBuf[:0], head...)
			continue
		}
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, len(prev))
		if !ok || shared+suffixLen == 0 {
			return fmt.Errorf("%w: key prefix/suffix bounds", ErrKeyBlockCorrupt)
		}
		cursor = next
		cur := append(curBuf[:0], prev[:shared]...)
		cur = append(cur, data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
		if bytes.Compare(prev, cur) >= 0 {
			return fmt.Errorf("%w: keys not strictly sorted", ErrKeyBlockCorrupt)
		}
		prev = append(prevBuf[:0], cur...)
	}
	if cursor != len(data) {
		return fmt.Errorf("%w: trailing key bytes", ErrKeyBlockCorrupt)
	}
	return nil
}

// FirstKeyInBlock returns a zero-copy slice of row 0's key.
func FirstKeyInBlock(data []byte, rows int) ([]byte, bool) {
	if rows <= 0 || len(data) < 4 {
		return nil, false
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	head, _, ok := readRestartKey(data, 0, numRestarts*4)
	return head, ok
}

// SeekKeyBlock returns the lower bound of key and whether it is an exact
// match. ok is false on malformed framing encountered along the search path.
// Use ValidateKeyBlock for full admission before repeated lookups.
func SeekKeyBlock(data []byte, rows int, key []byte) (rank int, found, ok bool) {
	if rows == 0 {
		return 0, false, len(data) == 0
	}
	if rows < 0 || rows > MaxWideStripeRows {
		return 0, false, false
	}
	blocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	table := blocks * 4
	if table > len(data) || int(binary.LittleEndian.Uint32(data)) != table {
		return 0, false, false
	}
	lo, hi := 0, blocks
	for lo < hi {
		mid := (lo + hi) / 2
		anchor, _, valid := readRestartKey(data, mid, table)
		if !valid {
			return 0, false, false
		}
		cmp := bytes.Compare(anchor, key)
		if cmp == 0 {
			return mid * KeyRestartInterval, true, true
		}
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0, false, true
	}
	block := lo - 1
	end := len(data)
	if lo < blocks {
		end = int(binary.LittleEndian.Uint32(data[lo*4:]))
		if end <= table || end >= len(data) {
			return 0, false, false
		}
	}
	head, cursor, valid := readRestartKey(data[:end], block, table)
	if !valid {
		return 0, false, false
	}
	var scratch [MaxLeafKeyBytes]byte
	candidate := append(scratch[:0], head...)
	limit := min(lo*KeyRestartInterval, rows)
	rank = limit
	for row := block*KeyRestartInterval + 1; row < limit; row++ {
		shared, n, pos, valid := DecodeFrontKeyDelta(data[:end], cursor, len(candidate))
		if !valid || n == 0 {
			return 0, false, false
		}
		suffix := data[pos : pos+n]
		// Equal prefixes cancel in the strict-order check.
		if bytes.Compare(candidate[shared:], suffix) >= 0 {
			return 0, false, false
		}
		candidate = append(candidate[:shared], suffix...)
		cursor = pos + n
		if rank == limit {
			if cmp := bytes.Compare(candidate, key); cmp >= 0 {
				rank, found = row, cmp == 0
			}
		}
	}
	if cursor != end {
		return 0, false, false
	}
	return rank, found, true
}

// AppendKeyFromBlock appends the key at row to dst.
func AppendKeyFromBlock(dst, data []byte, rows, row int) ([]byte, bool) {
	if row < 0 || row >= rows {
		return dst, false
	}
	numBlocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numBlocks * 4
	if tableBytes > len(data) {
		return dst, false
	}
	block := row / KeyRestartInterval
	head, cursor, ok := readRestartKey(data, block, tableBytes)
	if !ok {
		return dst, false
	}
	if row%KeyRestartInterval == 0 {
		return append(dst, head...), true
	}
	var scratch [MaxLeafKeyBytes]byte
	candidate := append(scratch[:0], head...)
	rowStart := block * KeyRestartInterval
	for r := rowStart + 1; r <= row; r++ {
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, len(candidate))
		if !ok {
			return dst, false
		}
		cursor = next
		candidate = append(candidate[:shared], data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
	}
	return append(dst, candidate...), true
}

// DecodeKeyBlockInto decodes all rows keys into reusable dst/arena slices.
func DecodeKeyBlockInto(data []byte, rows int, dst [][]byte, arena []byte) ([][]byte, []byte, bool) {
	dst = dst[:0]
	arena = arena[:0]
	if rows < 0 {
		return dst, arena, false
	}
	if rows == 0 {
		return dst, arena, true
	}
	numBlocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numBlocks * 4
	if tableBytes > len(data) {
		return dst, arena, false
	}
	initCap := cap(arena)
	cursor := tableBytes
	var prevStart, prevEnd int
	for row := range rows {
		if row%KeyRestartInterval == 0 {
			klen, n := binary.Uvarint(data[cursor:])
			if n <= 0 || klen == 0 || klen > MaxLeafKeyBytes || uint64(len(data)-cursor-n) < klen {
				return dst, arena, false
			}
			cursor += n
			start := len(arena)
			arena = append(arena, data[cursor:cursor+int(klen)]...)
			cursor += int(klen)
			prevStart, prevEnd = start, len(arena)
			dst = append(dst, arena[prevStart:prevEnd])
			continue
		}
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, prevEnd-prevStart)
		if !ok {
			return dst, arena, false
		}
		cursor = next
		start := len(arena)
		arena = append(arena, arena[prevStart:prevStart+shared]...)
		arena = append(arena, data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
		prevStart, prevEnd = start, len(arena)
		dst = append(dst, arena[prevStart:prevEnd])
	}
	if cap(arena) != initCap {
		off := 0
		for i := range dst {
			n := len(dst[i])
			dst[i] = arena[off : off+n : off+n]
			off += n
		}
	}
	return dst, arena, true
}
